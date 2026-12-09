// Inert DOM adapter reused from the accepted team-tree check. Production h,
// morph, AgentSessionPane and team renderers execute; host APIs alone are fake.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import { resolve } from 'node:path';
import { createContext, SourceTextModule, SyntheticModule } from 'node:vm';

export async function teamFixture({ members = sampleMembers(), agentsSource, editor = false, reviewOpen, writeLeaf, deferPaneRender } = {}) {
class Node {
  contains(node) { for (let p = node; p; p = p.parentNode) if (p === this) return true; return false; }
  remove() {
    if (!this.parentElement) return;
    const at = this.parentElement.children.indexOf(this);
    if (at >= 0) this.parentElement.children.splice(at, 1);
    this.parentElement = this.parentNode = null;
  }
}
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
    if (['input', 'textarea', 'select'].includes(tag)) this.value = '';
    if (tag === 'input') this.checked = false;
    this.data = {}; this.dataset = new Proxy(this.data, {
      set: (obj, key, value) => { obj[key] = String(value); this.attrs[dataAttr(key)] = String(value); return true; },
      deleteProperty: (obj, key) => { delete obj[key]; delete this.attrs[dataAttr(key)]; return true; },
    });
    this.className = ''; this.classList = new ClassList(this); this.isConnected = true; this.offsetParent = {}; this.scrollTop = 0;
    this.parentElement = null; this.parentNode = null;
    this.style = { setProperty(k, v) { this[k] = v; } };
  }
  get childNodes() { return this.children; }
  set innerHTML(value) { assert.equal(this.tagName, 'svg', 'only production SVG constants use innerHTML'); this.rawSVG = value; this.replaceChildren(); }
  get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); }
  append(...kids) { for (const kid of kids) this.insertBefore(kid instanceof Node ? kid : new Text(kid), null); }
  prepend(...kids) { const first = this.children[0] || null; for (const kid of kids) this.insertBefore(kid instanceof Node ? kid : new Text(kid), first); }
  after(...kids) {
    const parent = this.parentElement;
    if (!parent) return;
    const next = parent.children[parent.children.indexOf(this) + 1] || null;
    for (const kid of kids) parent.insertBefore(kid instanceof Node ? kid : new Text(kid), next);
  }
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
  contains(node) { for (let p = node; p; p = p.parentElement) if (p === this) return true; return false; }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === 'value' && ['input', 'select'].includes(this.tagName)) this.value = String(v);
    if (k === 'checked') this.checked = true;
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
  removeEventListener(k, fn) { this.events[k] = (this.events[k] || []).filter((listener) => listener !== fn); }
  matches(selector) {
    return selector.split(',').some((s) => {
      s = s.trim();
      if (s.startsWith('.')) return this.classList.contains(s.slice(1)) || this.className.split(/\s+/).includes(s.slice(1));
      if (s === '[data-since]') return this.dataset.since !== undefined;
      if (s === '[data-opaque]' || s === '[contenteditable]') return this.getAttribute(s.slice(1, -1)) !== null;
      const data = s.match(/^\[data-([a-z-]+)(?:="([^"]*)")?\]$/);
      if (data) return this.dataset[dataKey('data-' + data[1])] !== undefined && (data[2] === undefined || this.dataset[dataKey('data-' + data[1])] === data[2]);
      const attr = s.match(/^\[([a-z-]+)(?:="([^"]*)")?\]$/);
      if (attr) return this.getAttribute(attr[1]) !== null && (attr[2] === undefined || this.getAttribute(attr[1]) === attr[2]);
      return this.tagName === s;
    });
  }
  closest(selector) { return this.matches(selector) ? this : this.parentElement?.closest(selector) || null; }
  querySelectorAll(selector) {
    const selectors = selector.split(',').map((s) => s.trim());
    return walk(this).slice(1).filter((el) => el instanceof Element && selectors.some((s) =>
      s.startsWith(':scope > ') ? el.parentElement === this && el.matches(s.slice(9)) : el.matches(s)));
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  focus() { context.document.activeElement = this; }
  scrollIntoView() { this.scrolledIntoView = true; }
  click() {
    for (const fn of this.events.click || []) fn({ target: this, currentTarget: this, stopPropagation() {} });
  }
  getBoundingClientRect() { return { left: 0, bottom: 20 }; }
  get title() { return this.getAttribute('title') || ''; }
  set title(value) { this.setAttribute('title', value); }
  set textContent(v) { this.replaceChildren(new Text(v)); }
  get textContent() { return this.children.map((c) => c.textContent).join(''); }
}
const walk = (el) => [el, ...(el.children || []).flatMap(walk)];
const hasClass = (el, name) => el.classList?.contains(name);
const documentEvents = new Map();
const context = createContext({
  Node, console, navigator: { platform: 'Linux' }, window: { addEventListener() {} },
  document: {
    createElement: (tag) => new Element(tag), createElementNS: (_, tag) => new Element(tag),
    createTextNode: (s) => new Text(s),
    addEventListener(type, fn) { if (!documentEvents.has(type)) documentEvents.set(type, new Set()); documentEvents.get(type).add(fn); },
    removeEventListener(type, fn) { documentEvents.get(type)?.delete(fn); },
    dispatchEvent(event) { for (const fn of documentEvents.get(event.type) || []) fn(event); },
    querySelector: () => null, hidden: false, visibilityState: 'visible', hasFocus: () => true,
  },
  setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {}, queueMicrotask, AbortController, CSS: { escape: (s) => String(s) },
});

  context.document.body = new Element('body');
  context.document.activeElement = context.document.body;
  // Keep every VM module wrapper alive for the context's lifetime; Node 22 can
  // crash if GC collects a SyntheticModule/SourceTextModule while its exports
  // are still called across the VM boundary.
  const vmModules = [];
  context.__vmModules = vmModules;
  const synthetic = (values) => {
    const mod = new SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context });
    vmModules.push(mod);
    return mod;
  };
  const paneFiles = new Set(['agents.js', 'team.js', 'team-model.js', 'team-board-model.js', 'team-timeline-model.js', 'agent-members-model.js', 'lead-badge-model.js', 'team-workspace.js', 'task-report-comparison.js', 'team-report-search.js']);
  const url = (file) => process.env.ARGO_TEAM_BASE_WEB && !paneFiles.has(file)
    ? pathToFileURL(resolve(process.env.ARGO_TEAM_BASE_WEB, 'js', file)) : new URL('../js/' + file, import.meta.url);
  const read = (file) => readFile(url(file), 'utf8');
  const pure = (file) => import(url(file));
  const utilModule = new SourceTextModule(await read('util.js'), { context });
  vmModules.push(utilModule);
  const [time, brands, clis] = await Promise.all(['time-text.js', 'cli-brand-icons.js', 'clis.js'].map(pure));
  await utilModule.link((dep) => synthetic(dep === './time-text.js' ? time : dep === './cli-brand-icons.js' ? brands
    : dep === './clis.js' ? clis : dep === './fuzzy.js' ? { fuzzy() {} }
    : dep === './perf.js' ? { count() {} } : { hydratePageState() {}, mirrorWrite() {} }));
  await utilModule.evaluate();
  const util = { ...utilModule.namespace };
  class ScopedMap extends Map { bound() { return this; } hosts() { return ['fixture']; } }
  class ScopedSet extends Set { bound() { return this; } }
  const state = { hostID: 'fixture', agent: null, artifacts: null, member: null, editor, stat: null, reviewImport: null };
  const calls = [], leaves = [], panes = [], dialogs = [];
  const card = { run: 'lead', title: 'argo', leader: true, state: 'working', profile: 'Codex', ws: 'fixture-ws', members };
  const app = { agents: new Map([['lead', card]]), agentsByWs: new ScopedMap([['fixture-ws', [card]]]), terms: new Map(),
    settings: {}, profiles: [], wsId: 'fixture-ws', ws: { id: 'fixture-ws', roots: [] }, ui: { follow: {}, ctx: 'root:/fixture' } };
  const detail = () => ({ id: 'root', leader: true, title: 'argo', status: 'active', members: card.members, changes: [] });
  const api = {
    agent: async (run, options) => {
      calls.push(['agent', state.hostID, run, options]);
      const data = state.agent ? await state.agent(run, options) : detail();
      return options?.conditional ? { notModified: false, etag: '', data } : data;
    },
    artifacts: async (ws, run, options) => { calls.push(['artifacts', state.hostID, ws, run]); return state.artifacts ? state.artifacts(ws, run, options) : []; },
    member: async (run, id, options) => {
      calls.push(['member', state.hostID, run, id, options]);
      const data = state.member ? await state.member(id, options) : memberDetail(card.members.find((m) => String(m.id) === String(id)));
      return options?.conditional ? { notModified: false, etag: '', data } : data;
    },
    taskReportComparison: async (run, id, options) => {
      calls.push(['taskReportComparison', state.hostID, run, id, options]);
      return state.taskReports?.(run, id, options);
    },
    teamReportSearch: async (run, ws, query, options) => {
      calls.push(['teamReportSearch', state.hostID, run, ws, query, options]);
      return state.reportSearch(run, ws, query, options);
    },
    replyAgent: async (...args) => { calls.push(['replyAgent', ...args]); return {}; },
    stat: async (ws, path) => { calls.push(['stat', state.hostID, ws, path]); return state.stat ? state.stat(ws, path) : { dir: true }; },
  };
  const common = { ...util, app, api, apiFor: () => api, activeHostID: () => state.hostID,
    hostFocused: (id) => id === state.hostID, workspaceKey: (host, ws) => host + ':' + ws,
    HostScopedMap: ScopedMap, HostScopedSet: ScopedSet, activeClient: () => api, clientFor: () => api,
    hasCap: (cap) => state.editor && cap === 'editor', CAP: { editor: 'editor' }, allPanes: () => panes.filter(p => !p.disposed), visiblePane: () => true,
    createNotifySettingsSync: () => ({ start() {}, changed() {} }), createVisibleReporter: () => () => {},
    statusEl: (status) => util.h('span.st', { dataset: { status } }), stIcon: () => [], shortPath: (path) => path,
    agentCwd: (_ws, ...paths) => paths.find((p) => typeof p === 'string') || '', agentContext: () => app.ui.ctx,
    createPaneCloseButton: () => null, registerPaneType() {}, savePaneLeaf: writeLeaf || ((key, value) => leaves.push([key, value])),
    addPane: (leaf, options) => calls.push(['addPane', leaf, options]),
    deferRender: deferPaneRender || (() => false), soon: (fn) => fn, attentionCounts: () => ({ waiting: 0, error: 0 }),
    createImeGuard: () => ({ ownsKeyDown: () => false }),
    progressExtras: [],
    previewArtifact: async (file) => { calls.push(['previewArtifact', file]); },
    unseenIn: () => [],
    focusRef: () => ({ hostID: state.hostID, wsID: app.wsId }), stillFocused: (scope) => scope.hostID === state.hostID && scope.wsID === app.wsId,
    toast: (...args) => calls.push(['toast', ...args]), toastError: (prefix, err) => calls.push(['toastError', prefix, err.message]),
    modal: (options) => new Promise((resolve) => {
      const ctl = { close: (value) => resolve(value), box: new Element('div') };
      options.init?.(ctl);
      const dialog = { options, close: ctl.close };
      dialogs.push(dialog); context.document.body.append(options.body);
    }),
    keyTerminal: () => null,
  };
  const real = { './util.js': util, './time-text.js': time };
  for (const file of ['agentstate.js', 'usage.js', 'status-words.js', 'agent-insight-model.js',
    'agentplan-model.js', 'changes-model.js', 'effects-model.js', 'ask-model.js', 'env-diff-model.js', 'ime.js', 'focus.js', 'sidebar-model.js', 'linkage.js', 'error-model.js', 'redact.js']) {
    real['./' + file] = await pure(file);
  }
  function imports(source) {
    const result = new Map();
    for (const m of source.matchAll(/import\s*\{([\s\S]*?)\}\s*from\s*['"]([^'"]+)['"]/g)) {
      result.set(m[2], [...(result.get(m[2]) || []), ...m[1].split(',').map((name) => name.trim()).filter(Boolean)]);
    }
    for (const m of source.matchAll(/import\s*\*\s*as\s+\w+\s*from\s*['"]([^'"]+)['"]/g)) result.set(m[1], ['*']);
    return result;
  }
  async function load(file, expose = '') {
    const source = await (file === 'agents.js' && agentsSource ? readFile(agentsSource, 'utf8') : read(file));
    const deps = imports(source);
    const module = new SourceTextModule(source + expose, { context, identifier: file,
      importModuleDynamically: async (dep) => {
        assert.equal(dep, './review.js');
        if (state.reviewImport) await state.reviewImport.promise;
        const review = synthetic({ openReview: (ctx, fields) => {
          calls.push(['openReview', state.hostID, app.wsId, ctx, fields]);
          return reviewOpen?.(ctx, fields);
        } });
        await review.link(() => {}); await review.evaluate(); return review;
      },
    });
    vmModules.push(module);
    await module.link((dep) => {
      const values = {};
      for (const named of deps.get(dep) || []) {
        if (named === '*') { Object.assign(values, real[dep]); continue; }
        const [exported, local = exported] = named.split(/\s+as\s+/);
        values[exported] = real[dep]?.[exported] ?? common[local] ?? common[exported] ?? (() => {});
      }
      return synthetic(values);
    });
    await module.evaluate();
    return module.namespace;
  }
  // task-report-comparison and its team-model dependency must share the VM
  // graph; do not inject the latter through a native import boundary.
  real['./team-model.js'] = await load('team-model.js');
  // Keep the pane's count module in the VM graph; native import() here can
  // crash Node 22 while the preview is spawned by the isolated test runner.
  real['./agent-members-model.js'] = await load('agent-members-model.js');
  real['./lead-badge-model.js'] = await load('lead-badge-model.js');
  real['./navigation.js'] = await load('navigation.js');
  real['./team-board-model.js'] = await load('team-board-model.js');
  real['./team-timeline-model.js'] = await load('team-timeline-model.js');
  real['./team-report-search.js'] = await load('team-report-search.js');
  // Real clipboard writes: team-workspace's copy-id button exercises the
  // production copyText/toast path against the test context's navigator.
  // Must link before team-workspace.js, whose imports resolve at link time.
  real['./clipboard.js'] = await load('clipboard.js');
  real['./team-workspace.js'] = await load('team-workspace.js');
  real['./agent-name.js'] = await load('agent-name.js');
  const agents = await load('agents.js', '\nexport { AgentSessionPane, renderTeamView };');
  real['./agents.js'] = agents;
  for (const file of ['autonomy.js', 'board-model.js', 'ledger-model.js', 'error-model.js', 'delivery-model.js']) real['./' + file] = await pure(file);
  real['./task-report-comparison.js'] = await load('task-report-comparison.js');
  const team = await load('team.js');
  await load('agent-insight.js');
  const createPane = (leaf = {}) => {
    // Existing list tests opt in before the constructor's first load; board
    // tests pass teamLayout:'board' and exercise the production default.
    const p = new agents.AgentSessionPane({ id: 'lead@team', run: 'lead', teamLayout: 'list', ...leaf }, app.ui.ctx);
    panes.push(p); context.document.body.append(p.el); return p;
  };
  return { createPane, agents, util, context, Element, state, calls, card, app, detail, leaves, walk, navigation: real['./navigation.js'], team, api, dialogs,
    memberSnapshots: real['./agent-members-model.js'],
    workspace: real['./team-workspace.js'],
    dispatch: (node, type, extra = {}) => {
      assert.ok(node, 'event target exists');
      const event = { target: node, currentTarget: node, preventDefault() {}, stopPropagation() {}, ...extra };
      if (node._on?.[type]) return node._on[type](event);
      let result; for (const fn of node.events[type] || []) result = fn(event); return result;
    } };
}

export const settle = () => new Promise(setImmediate);
export function deferred() { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; }
export function sampleMembers(running = 12, history = 140) {
  const names = ['修复团队首屏加载，保留会话刷新与输入行为', '检查任务选择与键盘导航', '整合工作区两栏布局和完整任务名称', '核验真实父子层级与历史轮次', '修复侧栏和标签页的团队入口', '审查变更及最小必要验收', '核对加载失败后的重试', '整理独立可审的方案预览', '核验自动续跑与成员详情', '复核可见性与性能', '收集过程与产物证据', '检查中文输入状态保留'];
  const list = Array.from({ length: running + history }, (_, i) => ({
    id: 'task:fixture-' + i, name: names[i % names.length] + (i >= running ? ' · 已完成任务 ' + (i - running + 1) : ''),
    parentId: i === 2 ? 'task:fixture-0' : 'root', depth: i === 2 ? 2 : 1, status: i < running ? 'active' : 'complete',
    ended: i < running ? '0001-01-01T00:00:00Z' : '2026-11-14T01:00:00Z', cli: i % 3 ? 'Codex' : 'Kimi',
    task: { id: 'fixture-' + i, taskID: 'family-' + i, latest: 'fixture-' + i, round: 1, rounds: 1,
      state: i < running ? 'running' : 'done', outcome: i < running ? 'running' : 'reported_done', autonomy: 'full',
      cli: i % 3 ? 'Codex' : 'Kimi', workdir: '/fixture/argo', report: i < running ? null : { status: 'done', summary: '已完成任务与验收' },
      progress: i < running ? '已定位加载等待条件，正在验证最小修复。' : '' },
  }));
  list.push({ id: 'task:fixture-wait', name: '确认布局验收范围与后续集成顺序', parentId: 'root', depth: 1, status: 'waiting', cli: 'Codex',
    task: { id: 'fixture-wait', taskID: 'family-wait', latest: 'fixture-wait', round: 1, rounds: 1, state: 'running', outcome: 'blocked', autonomy: 'full', cli: 'Codex',
      question: { question: { text: '工作区预览已生成，等待 Lead 审阅具体布局。' } } } });
  return list;
}
export function memberDetail(member) {
  return { ...member, changes: [], assigned: member?.name ? member.name + '。完成授权范围内的实现，记录必要验收和未验证项。' : '',
    activity: member?.task?.progress, dispatch: member?.name || '', process: [], usage: { model: 'gpt-6.1-sol' } };
}
export function serialize(node) {
  const esc = (s) => String(s).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;');
  if (!node.tagName) return esc(node.textContent);
  const attrs = { ...node.attrs, ...(node.className ? { class: node.className } : {}) };
  const style = Object.entries(node.style || {}).filter(([, v]) => typeof v !== 'function').map(([k, v]) => k.replace(/[A-Z]/g, (s) => '-' + s.toLowerCase()) + ':' + v).join(';');
  if (style) attrs.style = style;
  const start = '<' + node.tagName + Object.entries(attrs).map(([k, v]) => ' ' + k + '="' + esc(v) + '"').join(' ') + '>';
  return start + (node.rawSVG || '') + (node.children || []).map(serialize).join('') + (['input', 'img', 'br', 'hr'].includes(node.tagName) ? '' : '</' + node.tagName + '>');
}
