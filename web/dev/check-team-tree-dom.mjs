// Executes the production tree model, sidebar row/keyboard handler and session
// opener with in-memory DOM/pane adapters. No browser, server or agent process.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createContext, runInContext, SourceTextModule, SyntheticModule } from 'node:vm';

class Node { contains(node) { for (let p = node; p; p = p.parentNode) if (p === this) return true; return false; } }
class Text extends Node {
  constructor(text) { super(); this.nodeType = 3; this.nodeName = '#text'; this.nodeValue = String(text); this.parentElement = null; this.parentNode = null; }
  get textContent() { return this.nodeValue; }
  set textContent(value) { this.nodeValue = String(value); }
}
const dataAttr = (key) => 'data-' + key.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase());
const dataKey = (attr) => attr.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
class ClassList {
  constructor(owner) { this.owner = owner; this.values = new Set(); }
  add(...names) { for (const name of names) this.values.add(name); this.sync(); }
  contains(name) { return this.values.has(name); }
  toggle(name, force) { if (force ?? !this.values.has(name)) this.values.add(name); else this.values.delete(name); this.sync(); }
  sync() { this.owner.className = [...this.values].join(' '); this.owner.attrs.class = this.owner.className; }
}
class Element extends Node {
  constructor(tag) {
    super(); this.nodeType = 1; this.nodeName = this.tagName = tag; this.attrs = {}; this.children = []; this.events = {};
    this.data = {}; this.dataset = new Proxy(this.data, {
      set: (obj, key, value) => { obj[key] = String(value); this.attrs[dataAttr(key)] = String(value); return true; },
      deleteProperty: (obj, key) => { delete obj[key]; delete this.attrs[dataAttr(key)]; return true; },
    });
    this.className = ''; this.classList = new ClassList(this); this.isConnected = true; this.offsetParent = {}; this.scrollTop = 0;
    this.parentElement = null; this.parentNode = null;
    this.style = { setProperty(k, v) { this[k] = v; } };
  }
  get childNodes() { return this.children; }
  get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); }
  append(...kids) { for (const kid of kids) this.insertBefore(kid instanceof Node ? kid : new Text(kid), null); }
  replaceChildren(...kids) {
    for (const child of this.children) child.parentElement = child.parentNode = null;
    this.children = []; this.append(...kids);
  }
  insertBefore(node, ref) {
    if (node.parentElement) {
      const at = node.parentElement.children.indexOf(node);
      if (at >= 0) node.parentElement.children.splice(at, 1);
    }
    node.parentElement = node.parentNode = this;
    const at = ref ? this.children.indexOf(ref) : -1;
    if (at < 0) this.children.push(node); else this.children.splice(at, 0, node);
    return node;
  }
  remove() {
    if (!this.parentElement) return;
    const at = this.parentElement.children.indexOf(this);
    if (at >= 0) this.parentElement.children.splice(at, 1);
    this.parentElement = this.parentNode = null;
  }
  contains(node) { for (let p = node; p; p = p.parentElement) if (p === this) return true; return false; }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k.startsWith('data-')) this.data[dataKey(k)] = String(v);
    if (k === 'class') { this.className = String(v); this.classList.values = new Set(this.className.split(/\s+/).filter(Boolean)); }
  }
  setAttributeNS(_ns, k, v) { this.setAttribute(k, v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  getAttributeNS(_ns, k) { return this.getAttribute(k); }
  hasAttributeNS(_ns, k) { return this.getAttribute(k) !== null; }
  removeAttribute(k) { delete this.attrs[k]; if (k.startsWith('data-')) delete this.data[dataKey(k)]; }
  removeAttributeNS(_ns, k) { this.removeAttribute(k); }
  addEventListener(k, fn) { (this.events[k] ||= []).push(fn); }
  matches(selector) {
    return selector.split(',').some((s) => {
      s = s.trim();
      if (s.startsWith('.')) return this.classList.contains(s.slice(1)) || this.className.split(/\s+/).includes(s.slice(1));
      if (s === '[data-since]') return this.dataset.since !== undefined;
      if (s === '[data-opaque]' || s === '[contenteditable]') return this.getAttribute(s.slice(1, -1)) !== null;
      const data = s.match(/^\[data-([a-z-]+)(?:="([^"]*)")?\]$/);
      if (data) return this.dataset[dataKey('data-' + data[1])] !== undefined && (data[2] === undefined || this.dataset[dataKey('data-' + data[1])] === data[2]);
      return this.tagName === s;
    });
  }
  closest(selector) { return this.matches(selector) ? this : this.parentElement?.closest(selector) || null; }
  querySelectorAll(selector) { return walk(this).slice(1).filter((el) => el instanceof Element && el.matches(selector)); }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  focus() { context.document.activeElement = this; }
  dispatch(type, fields = {}) {
    const event = { target: this, ...fields, defaultPrevented: false, stopped: false,
      preventDefault() { this.defaultPrevented = true; }, stopPropagation() { this.stopped = true; } };
    for (let node = this; node; node = node.parentElement) {
      event.currentTarget = node;
      for (const fn of node.events[type] || []) fn(event);
      if (event.stopped) break;
    }
    return event;
  }
  click() { this.dispatch('click', { detail: 0 }); }
  // In-memory DOM default activation; production handlers receive the event.
  key(key) {
    const event = this.dispatch('keydown', { key });
    if (!event.defaultPrevented && this.tagName === 'button' && (key === 'Enter' || key === ' ')) this.click();
    return event;
  }
  getBoundingClientRect() { return { left: 0, bottom: 20 }; }
  get title() { return this.getAttribute('title') || ''; }
  set title(value) { this.setAttribute('title', value); }
  set textContent(v) { this.replaceChildren(new Text(v)); }
  get textContent() { return this.children.map((c) => c.textContent).join(''); }
}
const walk = (el) => [el, ...(el.children || []).flatMap(walk)];
const hasClass = (el, name) => el.classList?.contains(name);
const context = createContext({
  Node, console, navigator: { platform: 'Linux' }, window: { addEventListener() {} },
  document: {
    createElement: (tag) => new Element(tag), createElementNS: (_, tag) => new Element(tag),
    createTextNode: (s) => new Text(s), addEventListener() {}, removeEventListener() {},
    querySelector: () => null, hidden: false, visibilityState: 'visible', hasFocus: () => true,
  },
  setTimeout, clearTimeout, setInterval, clearInterval,
});
const synthetic = (exports) => new SyntheticModule(Object.keys(exports), function () {
  for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
}, { context });
const utilModule = new SourceTextModule(await readFile(new URL('../js/util.js', import.meta.url), 'utf8'), { context });
const timeText = await import('../js/time-text.js');
const brandIcons = await import('../js/cli-brand-icons.js');
await utilModule.link((path) => synthetic(path === './perf.js' ? { count() {} }
  : path === './page-state.js' ? { hydratePageState() {}, mirrorWrite() {} }
    : path === './time-text.js' ? { ...timeText }
      : path === './cli-brand-icons.js' ? { ...brandIcons } : { cliIcon() {}, fuzzy() {} }));
await utilModule.evaluate();
const rawUtil = { ...utilModule.namespace };
const h = rawUtil.h;
const util = {
  ...rawUtil, isMac: false,
  icon: (name) => h('span.icon.' + name),
  cliLogo: (name) => h('span.logo', { dataset: { cli: name || '' } }),
};
class ScopedMap extends Map { bound() { return this; } }
class ScopedSet extends Set { bound() { return this; } }
const noop = () => {};
const common = {
  bus: util.bus, store: { get: (_, fallback) => fallback, set() {} }, storageSlot: (key) => key,
  HostScopedMap: ScopedMap, HostScopedSet: ScopedSet, activeHostID: () => 'self', pageHostID: () => 'self', sameHostID: (a, b) => a === b,
  isMac: false, soon: (fn) => fn, debounce: (fn) => fn, CAP: {}, CTX_MRU_KEY: 'ctx-mru',
  app: { settings: {}, agentsByWs: new Map(), restorePending: new Map(), projectLayout: {}, ui: {} },
  statusEl: (tone) => h('span.st.' + tone), statusText: (s) => ({ active: '运行中', waiting: '等你回答', complete: '已完成', pending: '排队中' }[s] || s || '未知'),
  allPanes: () => [], revealPane() {}, addPane() { return null; }, registerPaneType() {},
  createNotifySettingsSync: () => ({ start() {}, changed() {} }), createVisibleReporter: () => () => {},
  isUnread: () => false, attentionCounts: () => ({ waiting: 0, error: 0 }),
  api: {}, apiFor: () => ({}), activeClient: () => ({}), clientFor: () => ({}),
};
const real = {
  './util.js': util,
  './team-model.js': await import('../js/team-model.js'),
  './sidebar-model.js': await import('../js/sidebar-model.js'),
  './sidebar-subagents-model.js': await import('../js/sidebar-subagents-model.js'),
  './lead-badge-model.js': await import('../js/lead-badge-model.js'),
  './navigation.js': await import('../js/navigation.js'),
};
function imported(source) {
  const deps = new Map();
  for (const match of source.matchAll(/import\s*\{([\s\S]*?)\}\s*from\s*['"]([^'"]+)['"]/g)) {
    const names = match[1].split(',').map((part) => part.trim()).filter(Boolean).map((part) => {
      const [exported, local] = part.split(/\s+as\s+/).map((s) => s.trim());
      return { exported, local: local || exported };
    });
    deps.set(match[2], [...(deps.get(match[2]) || []), ...names]);
  }
  return deps;
}
async function load(path, overrides = {}, expose = '') {
  const source = await readFile(new URL(path, import.meta.url), 'utf8');
  const module = new SourceTextModule(source + expose, { context, identifier: path });
  await module.link((dep) => {
    const names = imported(source).get(dep);
    const values = {};
    for (const { exported, local } of names) {
      const special = overrides[dep]?.[local] ?? overrides[dep]?.[exported];
      const supplied = special ?? real[dep]?.[exported] ?? common[local] ?? common[exported] ?? noop;
      values[exported] = supplied;
    }
    return synthetic(values);
  });
  await module.evaluate();
  return module;
}

// Execute the complete production project/workspace/Agent render path. Historical
// workers remain in the summary for counts and team details, never sidebar rows.
const sidebarApp = {
  wsId: 'other', settings: {}, agentsByWs: new ScopedMap(), restorePending: new Map(),
  projectLayout: { groups: [], pinnedWorkspaces: [] }, ui: { ctx: 'root:/repo' }, git: new Map(),
};
const picks = [], terminalOpens = [], entryEvents = [];
const background = { byWs: {}, more: 0, open: true };
let pick = async (ws, ctx, host) => { picks.push([ws, ctx, host]); sidebarApp.wsId = ws; };
const sidebar = await load('../js/sidebar.js', {
  './state.js': { app: sidebarApp, isFocusedWs: ws => sidebarApp.wsId === ws.id },
  './project-layout-model.js': await import('../js/project-layout-model.js'),
  './workspace-lineage-model.js': await import('../js/workspace-lineage-model.js'),
  './contexts.js': { focusPaths: () => ['root:/repo'] },
  './manual-agents.js': { unmanagedAgents: () => [] },
  './git-op-model.js': { opsOf: () => [] },
  './sparse-model.js': { sparseRoots: () => [] },
  './workspace-notes-model.js': { hasDetails: () => false },
  './agent-insight-model.js': await import('../js/agent-insight-model.js'),
  './bgtasks-model.js': await import('../js/bgtasks-model.js'),
  './bgtasks.js': {
    bgTasks: wsId => background.byWs[wsId] || [], bgTasksMore: () => background.more,
    bgTasksOpen: () => background.open, toggleBgTasks: () => { background.open = !background.open; },
    openBgTask: () => { throw new Error('removed sidebar task entry must not open'); }, initBgTasks: noop,
  },
  './terminals.js': { openTerminal: (id, options) => { terminalOpens.push([id, options]); return true; }, sshDrops: () => [] },
}, `
export { onTreeKey, renderProjects };
export function mountFixtureTree(tree) {
  treeEl = tree;
  hooks = { pick: (...args) => globalThis.fixturePick(...args) };
}
`);
context.fixturePick = (...args) => pick(...args);
util.bus.on('agent-session-view', event => entryEvents.push(event));
const tree = new Element('div');
sidebar.namespace.mountFixtureTree(tree);
tree.addEventListener('keydown', sidebar.namespace.onTreeKey);
const project = { id: 'p', name: 'Argo 项目', path: '/repo' };
const ws = { id: 'ws', hostID: 'self', projectId: 'p', name: '主要工作区', path: '/repo/ws', roots: [{ path: '/repo', linked: false }] };
const projects = [project, { id: 'p2', name: '其他项目', path: '/other' }];
const workspaces = [ws, { ...ws, id: 'ws2', projectId: 'p2', name: '其他工作区', path: '/other/ws' }];
const metrics = [];
function renderSidebar(history, tasksByWs = {}, { active = 'ws', open = true } = {}) {
  background.byWs = tasksByWs;
  background.open = open;
  sidebarApp.wsId = active;
  const members = Array.from({ length: history }, (_, i) => ({
    id: `task:history-${i}`, name: `历史任务 ${i} 的完整长标题保留到团队主视图`,
    depth: null, task: { id: `history-${i}`, taskID: `history-${i}`, latest: `history-${i}`,
      round: 1, rounds: 1, state: 'done', outcome: 'reported_done', role: 'coder' },
  }));
  members.push(...Array.from({ length: 12 }, (_, i) => ({ id: `native-${i}`, status: 'active', ended: '0001-01-01T00:00:00Z' })));
  const agent = { run: 'lead', ws: 'ws', terminal: 'term', context: 'root:/repo', title: 'argo',
    leader: true, profile: 'Codex', engine: 'codex', state: 'working', members, created: new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString() };
  sidebarApp.agentsByWs.set('ws', [agent, { ...agent, run: 'ordinary', terminal: 'plain', title: '预览', leader: false, members: [], created: new Date(Date.now() - 23 * 60 * 60 * 1000).toISOString() }]);
  const out = [], drawnItems = [];
  sidebar.namespace.renderProjects({ view: { id: 'self', kind: 'local', name: '本地' }, focused: true, projects, workspaces },
    { multi: false, needle: '', activeFilter: 'all', out, currentAgent: 'term', nextGroups: new Map(), drawnItems, cards: new Map() });
  for (const node of out) if (node._sidebarChildren) node.replaceChildren(...node._sidebarChildren);
  tree.replaceChildren(...out);
  const rows = tree.querySelectorAll('.t-row');
  assert.deepEqual(rows.filter(r => r.dataset.kind !== 'task').map(r => r.dataset.id), ['project:p', 'ws:ws', 'agent:term', 'agent:plain', 'project:p2', 'ws:ws2']);
  assert.deepEqual(rows.filter(r => r.dataset.kind === 'task').map(r => r.dataset.id),
    Object.values(tasksByWs).flat().map(t => 'task:' + t.id));
  assert.equal(tree.querySelectorAll('.bgtasks-row, .bgtask-row, .bgteam-row, .bgtasks-more').length, 0);
  assert.doesNotMatch(tree.textContent, /没有 Lead 的后台任务|另有 \d+ 个任务未显示/);
  assert.equal(tree.querySelectorAll('.team-member-row').length, 0);
  assert.doesNotMatch(tree.textContent, /父级未记录|coder|第 1 轮|历史任务/);
  assert.equal(tree.querySelectorAll('.agent-team-entry').length, 1);
  const lead = rows.find(r => r.dataset.id === 'agent:term');
  assert.equal(lead.getAttribute('aria-expanded'), null);
  assert.match(lead.getAttribute('aria-label'), /^argo/);
  assert.equal(lead.querySelector('.agent-title').textContent, 'argo');
  const teamEntry = lead.querySelector('.agent-team-entry');
  assert.equal(teamEntry.querySelector('.agent-team-count').textContent, '12');
  assert.equal(lead.querySelectorAll('.agent-team-entry').length, 1, 'the running count is in the sole team entry');
  metrics.push({ history, treeRows: rows.length, elements: walk(tree).filter(n => n.nodeType === 1).length,
    agentRows: tree.querySelectorAll('.agent-row').length, workerRows: 0, teamButtons: 1 });
  return lead;
}
for (const size of [10, 20, 140]) renderSidebar(size);
assert.equal(new Set(metrics.map(m => m.elements)).size, 1, 'sidebar DOM stays constant as history grows');
const standalone = { id: 'standalone', name: 'standalone', cli: 'codex', state: 'running', created: new Date().toISOString() };
for (const open of [false, true]) renderSidebar(10, { ws: [standalone] }, { open });
renderSidebar(10, { ws2: [{ ...standalone, id: 'other-ws-task' }] }, { active: 'ws2' });
// An empty project/workspace collection has no background placeholder or empty card.
sidebarApp.wsId = 'ws';
background.byWs = { ws: [standalone] };
const emptyOut = [], emptyDrawn = [];
sidebar.namespace.renderProjects({ view: { id: 'self', kind: 'local', name: '本地' }, focused: true, projects, workspaces: [] },
  { multi: false, needle: '', activeFilter: 'all', out: emptyOut, currentAgent: 'term', nextGroups: new Map(), drawnItems: emptyDrawn, cards: new Map() });
for (const node of emptyOut) if (node._sidebarChildren) node.replaceChildren(...node._sidebarChildren);
tree.replaceChildren(...emptyOut);
assert.equal(tree.querySelectorAll('.bgtasks-row, .bgtask-row, .bgteam-row, .bgtasks-more, .ws-card').length, 0);
assert.doesNotMatch(tree.textContent, /没有 Lead 的后台任务/);
console.log('sidebar background section: present/missing tasks, expanded/collapsed, workspace switch and empty workspaces passed');
console.log('sidebar DOM:', JSON.stringify(metrics));
const flush = () => new Promise(resolve => setImmediate(resolve));
const leadRow = renderSidebar(140);
const teamButton = leadRow.querySelector('.agent-team-entry');
assert.equal(teamButton.getAttribute('aria-label'), '查看团队：argo，主 Agent（Lead），主数字仅统计运行中成员，不含启动中、排队或待回复；运行中12个，启动中0个，排队0个，待回复0个，运行中，状态已持续 1d');
assert.equal(teamButton.getAttribute('type'), 'button');
assert.equal(teamButton.getAttribute('tabindex'), '-1', 'one row-level Tab stop; ArrowRight reaches the team action');
teamButton.click();
await flush();
assert.deepEqual(picks, [['ws', 'root:/repo', 'self']]);
assert.equal(terminalOpens.length, 0, 'team click does not open a terminal');
assert.deepEqual(entryEvents.map(({ run, view, member }) => ({ run, view, member })), [{ run: 'lead', view: 'team', member: null }]);
assert.equal(typeof entryEvents[0].intent, 'function');
assert.equal(entryEvents[0].intent(), true, 'the team entry carries its live navigation intent');
function key(target, name) {
  let prevented = false;
  sidebar.namespace.onTreeKey({ target, key: name, preventDefault() { prevented = true; } });
  return prevented;
}
leadRow.focus();
assert.equal(key(leadRow, 'ArrowRight'), true);
assert.equal(context.document.activeElement, teamButton, 'ArrowRight reaches the named team entry');
for (const name of ['Enter', ' ']) {
  assert.equal(teamButton.key(name).defaultPrevented, false, 'native activation is not swallowed');
  await flush();
}
assert.equal(entryEvents.length, 3, 'pointer click and both native keyboard activations open the team root');
teamButton.key('ArrowLeft');
assert.equal(context.document.activeElement, leadRow, 'ArrowLeft returns from the team button');
teamButton.focus(); teamButton.key('Escape');
assert.equal(context.document.activeElement, leadRow, 'Escape returns from the team button');
for (const name of ['Enter', ' ']) {
  key(leadRow, name);
  await flush();
}
assert.deepEqual(terminalOpens.map(([id]) => id), ['term', 'term'], 'Enter/Space on the Agent row reach the Lead terminal');
key(leadRow, 'ArrowDown');
assert.equal(context.document.activeElement.dataset.id, 'agent:plain', 'next Agent remains reachable');
key(leadRow, 'End');
assert.equal(context.document.activeElement.dataset.id, 'ws:ws2', 'history never hides later project navigation');
console.log('sidebar entry: production click, ArrowRight, button Enter/Space default activation, ArrowLeft/Escape, row Enter/Space and End passed');

const selected = [];
const existing = {
  kind: 'agent-session', key: 'agent-session:lead@team', run: 'lead', selected: null,
  openMember(id) { this.selected = id; selected.push(id); },
  back() { this.selected = null; selected.push(null); },
};
let added = 0;
const revealed = [];
const app = {
  agents: new Map([['lead', { run: 'lead', title: 'Lead' }]]), agentsByWs: new Map(),
  settings: {}, ui: { ctx: 'root:/repo', follow: {} },
};
const agentsModule = await load('../js/agents.js', {
  './state.js': { app },
  './terminals.js': {
    allPanes: () => [existing], revealPane: (key) => revealed.push(key), addPane: () => { added++; return null; },
  },
  './usage.js': { usagePercent: () => null, usageMetrics: () => ({}) },
}, `
export { renderTeamView };
`);
assert.equal(agentsModule.namespace.openAgentSession('lead', { member: 'task:t1' }), true);
assert.equal(agentsModule.namespace.openAgentSession('lead', { member: 'task:t2' }), true);
util.bus.emit('agent-session-view', { run: 'lead', member: 'task:t3' });
assert.deepEqual(selected, ['task:t1', 'task:t2', 'task:t3']);
assert.equal(added, 0, 'every member reuses the same existing team pane');
assert.deepEqual(revealed, Array(3).fill('agent-session:lead@team'));
for (const legacyOptions of ['team', null]) {
  assert.equal(agentsModule.namespace.openAgentSession('lead', legacyOptions), true);
  assert.equal(selected.length, 3, 'legacy view/null payloads do not clear or invent a member');
}

util.bus.emit('agent-session-view', { run: 'lead', view: 'team', member: null });
assert.equal(existing.selected, 'task:t3', 'team entry preserves the selected member in its workspace');
assert.equal(selected.at(-1), 'task:t3');
assert.equal(added, 0, 'team workspace entry reuses the existing pane');

// Ordinary session detail keeps native depth unknown instead of presenting it as level
// zero/one. treeDepth, when present, is display state and never rewrites depth.
const detailRecords = [
  { id: 'known', name: '已知层级', depth: 2, treeDepth: 4, status: 'active' },
  { id: 'null-depth', name: '空层级', depth: null, treeDepth: 2, status: 'active' },
  { id: 'missing-depth', name: '缺省层级', status: 'active' },
];
const detailBody = new Element('div');
agentsModule.namespace.renderTeamView({
  agent: null, detail: { id: 'root', leader: false, members: detailRecords }, selected: null, openMember: noop,
}, detailBody);
const detailRow = (id) => walk(detailBody).find((el) => el.dataset?.key === 'member:' + id);
assert.equal(detailRow('known').style.paddingLeft, '64px', 'treeDepth controls indentation independently');
for (const id of ['null-depth', 'missing-depth']) {
  assert.ok(detailRow(id).textContent.includes('层级未记录'), id + ': visible unknown-depth label');
  assert.ok(detailRow(id).getAttribute('aria-label').includes('层级未记录'), id + ': accessible unknown-depth label');
}
for (const id of ['root', 'known']) {
  assert.ok(!detailRow(id).textContent.includes('层级未记录'), id + ': no false unknown label');
  assert.ok(!detailRow(id).getAttribute('aria-label').includes('层级未记录'), id + ': no false unknown aria');
}
assert.equal(detailRow('null-depth').style.paddingLeft, '36px');
assert.equal(detailRow('missing-depth').style.paddingLeft, '8px', 'display fallback is not a recorded level');
assert.equal(detailRecords[1].depth, null);
assert.equal(Object.hasOwn(detailRecords[2], 'depth'), false);

const created = {
  kind: 'agent-session', key: 'agent-session:lead@team', run: 'lead',
  openMember(id) { selected.push(id); },
  back() { selected.push(null); },
};
const newPaneModule = await load('../js/agents.js', {
  './state.js': { app },
  './terminals.js': {
    allPanes: () => [], revealPane: (key) => revealed.push(key), addPane: () => { added++; return created; },
  },
});
assert.equal(newPaneModule.namespace.openAgentSession('lead', { member: 'task:new' }), true);
assert.equal(added, 1, 'only the first open creates the team pane');
assert.equal(selected.at(-1), 'task:new', 'a new team pane also lands on the requested member');

assert.equal(newPaneModule.namespace.openAgentSession('lead', { member: null }), true);
assert.equal(selected.at(-1), 'task:new', 'team entry leaves initial selection to the new pane');

// A team refresh retains keyed members without retaining their old data or
// handlers. The one-second clock skips hidden panes and unchanged labels, but
// still writes every active label when its minute advances.
{
  const livePanes = [], roleClicks = [], planClicks = [], openCalls = [], intervals = new Map();
  let nextInterval = 1, now = Date.now();
  context.setInterval = (fn, ms) => { const id = nextInterval++; intervals.set(id, { fn, ms }); return id; };
  context.clearInterval = (id) => intervals.delete(id);
  runInContext(`Date.now = () => ${now};`, context);
  const sessionApp = {
    agents: new ScopedMap(), agentsByWs: new ScopedMap(), workspaces: [], wsId: 'ws',
    settings: {}, restorePending: new Map(), projectLayout: {}, ui: { follow: {} },
  };
  const session = await load('../js/agents.js', {
    './state.js': { app: sessionApp },
    './terminals.js': {
      allPanes: () => livePanes,
      openTerminal: (id, options) => openCalls.push([id, options]),
      statusEl: (status, { label } = {}) => h('span.status', { dataset: { status } }, label || status),
    },
    './util.js': { cliLogo: (cli) => h('span.logo', cli || '') },
    './agent-insight-model.js': await import('../js/agent-insight-model.js'),
    './agentplan.js': { planChip: (plan) => plan ? h('button.plan', { type: 'button', dataset: { plan: plan.id }, onclick: () => planClicks.push(plan.id) }, plan.label) : null },
    './usage.js': { usagePercent: () => null, usageMetrics: () => ({}), usageText: () => '', isStuck: () => false },
  }, `export { AgentSessionPane };`);
  session.namespace.memberExtras.push((m, a, { detail }) => !detail && m.task
    ? h('button.member-role', { key: 'role:' + m.id, type: 'button', dataset: { roleFor: m.id }, onclick: () => roleClicks.push(m.task.role) }, m.task.role)
    : null);

  const zero = '0001-01-01T00:00:00.000Z', iso = (ms) => new Date(ms).toISOString();
  const members = [];
  for (let i = 0; i < 20; i++) members.push({
    id: `active-${i}`, name: `活跃 ${i}`, status: 'active', started: iso(now - 600000), ended: zero, now: '正在实现',
    ...(i === 0 ? { task: { role: 'implementer' }, plan: { id: 'plan-old', label: '旧计划' } } : {}),
  });
  for (let i = 0; i < 200; i++) members.push({ id: `done-${i}`, name: `结束 ${i}`, status: 'complete', started: iso(now - 1200000), ended: iso(now - 600000) });
  const pane = Object.create(session.namespace.AgentSessionPane.prototype);
  Object.assign(pane, {
    kind: 'agent-session', key: 'agent-session:lead@team', run: 'lead', agent: { run: 'lead', profile: 'claude', state: 'working', terminal: 'term-old', hostID: 'self', ws: 'ws' },
    detail: { id: 'root', leader: false, title: 'Agent', members }, selected: null,
    disposed: false, body: new Element('div'), el: new Element('div'), updateHeader: noop,
    memberNavigation: null, openMember: noop,
  });
  pane.el.append(pane.body); livePanes.push(pane);
  const memberRows = () => new Map(walk(pane.body).filter((el) => el.dataset?.key?.startsWith('member:')).map((el) => [el.dataset.key.slice(7), el]));
  pane.render();
  const beforeRows = memberRows(), beforeRole = walk(pane.body).find((el) => el.dataset?.roleFor === 'active-0');
  const beforePlan = walk(beforeRows.get('active-0')).find((el) => el.dataset?.plan);
  const beforeOpen = walk(pane.body).find((el) => el.tagName === 'button' && el.textContent === '切到终端');
  assert.equal(beforeRows.size, 221);
  assert.match(beforeRows.get('active-0').textContent, /已 10 分钟/);

  const refreshed = members.map((m) => ({ ...m }));
  refreshed[0] = { ...refreshed[0], name: '活跃新名字', now: '正在新阶段', started: iso(now - 1200000),
    task: { role: 'reviewer' }, plan: { id: 'plan-new', label: '新计划' } };
  refreshed[20] = { ...refreshed[20], status: 'error' };
  pane.agent = { ...pane.agent, terminal: 'term-new' };
  pane.detail = { ...pane.detail, members: refreshed };
  pane.render();
  const afterRows = memberRows();
  assert.equal(afterRows.size, 221);
  for (const [id, row] of beforeRows) assert.equal(afterRows.get(id), row, `member node retained: ${id}`);
  const active = afterRows.get('active-0');
  assert.match(active.textContent, /活跃新名字/);
  assert.match(active.textContent, /正在新阶段/);
  assert.match(active.textContent, /已 20 分钟/);
  const afterRole = walk(pane.body).find((el) => el.dataset?.roleFor === 'active-0');
  const afterPlan = walk(active).find((el) => el.dataset?.plan);
  assert.notEqual(afterRole, beforeRole, 'member extensions keep their own DOM lifetime');
  assert.notEqual(afterPlan, beforePlan, 'plan controls keep their own captured nodes');
  assert.equal(afterRole.textContent, 'reviewer');
  assert.equal(afterPlan.textContent, '新计划');
  afterRole.click(); afterPlan.click();
  assert.deepEqual(roleClicks, ['reviewer'], 'role click uses the refreshed member');
  assert.deepEqual(planClicks, ['plan-new'], 'plan click uses the refreshed plan');
  const afterOpen = walk(pane.body).find((el) => el.tagName === 'button' && el.textContent === '切到终端');
  assert.notEqual(afterOpen, beforeOpen, 'dynamic actions keep the body replacement lifecycle');
  afterOpen.click();
  assert.equal(openCalls.length, 1);
  assert.equal(openCalls[0][0], 'term-new', 'production action uses the refreshed terminal');
  assert.equal(openCalls[0][1].hostID, 'self');
  assert.equal(openCalls[0][1].ws, 'ws');
  const changedStatus = walk(afterRows.get('done-0')).find((el) => el.dataset?.status);
  assert.equal(changedStatus.dataset.status, 'error');
  assert.equal(changedStatus.textContent, 'error');

  const ticks = pane.body.querySelectorAll('[data-since]');
  assert.equal(ticks.length, 20);
  const firstTick = walk(active).find((el) => el.dataset?.since);
  const secondTick = walk(afterRows.get('active-1')).find((el) => el.dataset?.since);
  let queries = 0, writes = 0;
  const query = pane.el.querySelectorAll.bind(pane.el);
  pane.el.querySelectorAll = (selector) => { queries++; return query(selector); };
  for (const node of ticks) {
    let value = node.textContent;
    Object.defineProperty(node, 'textContent', { configurable: true, get: () => value, set(next) { writes++; value = String(next); } });
  }
  const fire = () => { assert.equal(intervals.size, 1); const id = intervals.keys().next().value; intervals.get(id).fn(); };
  const sample = () => { queries = writes = 0; fire(); return { queries, writes }; };
  pane.el.offsetParent = null;
  assert.deepEqual(sample(), { queries: 0, writes: 0 }, 'hidden pane does no DOM work');
  pane.el.offsetParent = {};
  pane.refit();
  assert.deepEqual(sample(), { queries: 1, writes: 0 }, 'unchanged labels are not rewritten');
  context.document.hidden = true;
  assert.deepEqual(sample(), { queries: 0, writes: 0 }, 'hidden page does no DOM work');
  context.document.hidden = false;
  pane.refit();
  now += 60000; runInContext(`Date.now = () => ${now};`, context);
  assert.deepEqual(sample(), { queries: 1, writes: 20 }, 'all active labels advance');
  assert.equal(firstTick.textContent, '已 21 分钟', 'retained node uses the refreshed timestamp');
  assert.equal(secondTick.textContent, '已 11 分钟');
  intervals.clear();

  // Drawer extension sections share the same clock, with fresh drawer nodes on
  // every body rebuild. Exercise that production path via drawerSections.
  const secState = (env, t) => `剩余 ${Math.max(0, Math.round((new Date(env.expiresAt).getTime() - t) / 60000))}m`;
  session.namespace.drawerSections.push((a) => {
    const env = a?.extEnv;
    if (!env) return null;
    const text = secState(env, now);
    const label = h('span.ext-env-time', { dataset: { since: env.seen }, title: text }, text);
    label._tick = (t) => {
      const next = secState(env, t);
      if (label.textContent !== next) { label.textContent = next; label.title = next; }
    };
    return h('div.ext-env-sec', label);
  });
  const env = { id: 'env-1', expiresAt: iso(now + 30 * 60000), seen: iso(now) };
  pane.agent = { ...pane.agent, extEnv: env };
  pane.render();
  const before = pane.body.querySelector('.ext-env-sec').querySelector('[data-since]');
  const envRefreshed = { ...env, expiresAt: iso(now + 20 * 60000) };
  pane.agent = { ...pane.agent, extEnv: envRefreshed };
  pane.render();
  const retained = pane.body.querySelector('.ext-env-sec').querySelector('[data-since]');
  assert.notEqual(retained, before, 'extension section state follows the current drawer generation');
  const expected = secState(envRefreshed, now);
  retained.textContent = expected;
  let extWrites = 0, value = expected;
  Object.defineProperty(retained, 'textContent', { configurable: true, get: () => value, set(next) { extWrites++; value = String(next); } });
  retained._tick(now);
  assert.equal(extWrites, 0, 'unchanged extension section text is not rewritten');
  retained._tick(now + 60000);
  assert.equal(extWrites, 1, 'changed extension section text is written once');
  assert.equal(retained.textContent, secState(envRefreshed, now + 60000));
  assert.equal(retained.title, retained.textContent);
}
console.log('team model/DOM/keyboard, keyed member refresh and hidden/same-text clock checks passed');
