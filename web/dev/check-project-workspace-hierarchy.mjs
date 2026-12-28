// Offline integration acceptance of the production sidebar, refresh and create
// flows. Reuse the existing inert DOM adapter; no browser, server or real state.
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const root = process.env.ARGO_HIERARCHY_SOURCE
  ? pathToFileURL(resolve(process.env.ARGO_HIERARCHY_SOURCE) + '/') : new URL('../../', import.meta.url);
const adapterURL = new URL('./check-team-tree-dom.mjs', import.meta.url);
const sourceURL = new URL('web/dev/check-team-tree-dom.mjs', root);
const adapter = await readFile(adapterURL, 'utf8');
const end = adapter.indexOf('// Execute the complete production project/workspace/Agent render path.');
assert.ok(end > 0, 'reuse only the generic existing DOM/module adapter');
const prelude = adapter.slice(0, end)
  .replaceAll('import.meta.url', JSON.stringify(sourceURL.href))
  .replace(/(['"])(\.\.\/js\/[^'"]+)\1/g, (_match, _quote, path) => JSON.stringify(new URL(path, sourceURL).href));
const { context, common, real, util, h, Element, walk, load } = await import('data:text/javascript,' + encodeURIComponent(
  prelude + '\nexport { context, common, real, util, h, Element, walk, load };\n//# sourceURL=hierarchy-dom-adapter.mjs'));
Element.prototype.hasAttribute = function (name) { return this.getAttribute(name) !== null; };
const domValue = node => node.nodeType === 3 ? node.nodeValue : {
  tag: node.tagName, attrs: Object.entries(node.attrs).sort(), children: node.childNodes.map(domValue),
};
Element.prototype.isEqualNode = function (other) { return JSON.stringify(domValue(this)) === JSON.stringify(domValue(other)); };
context.setInterval = context.setTimeout = () => 1;
context.clearInterval = context.clearTimeout = () => {};
const clone = value => JSON.parse(JSON.stringify(value));
const saved = new Map([
  ['loom.sidebar.projects.collapsed', ['p2']], ['loom.sidebar.workspaces.collapsed', ['w3']],
]);
const storageWrites = [], calls = [], menus = [], dialogs = [], picks = [];
const store = { get: (key, fallback) => saved.has(key) ? clone(saved.get(key)) : fallback,
  set: (key, value) => { saved.set(key, clone(value)); storageWrites.push(key); } };
store.peek = store.get;
Object.assign(real['./util.js'], { store, debounce: () => () => {}, soon: fn => fn });
Object.assign(common, { store });
const view = { id: 'self', kind: 'local', name: '本地', online: true, state: 'online' };
const project = id => ({ id, name: `项目${id}这是很长的中文项目名称`, path: `/repo/${id}`, roots: [{ path: `/repo/${id}` }] });
const workspace = (id, projectId) => ({ id, projectId, name: `工作区${id}这是很长的中文工作区名称`,
  path: `/repo/${projectId}/worktrees/${id}`, roots: [{ path: `/repo/${projectId}`, linked: false }],
  tasks: [], tags: ['保留标签'], hostID: 'self' });
const server = {
  // Group member order deliberately conflicts with custom project order.
  projects: ['p3', 'p1', 'p2', 'p4'].map(project),
  workspaces: [workspace('w1', 'p1'), workspace('w2', 'p2'), workspace('w3', 'p3')],
  layout: { groups: [
    { id: 'g1', name: '旧组一', collapsed: true, projectIds: ['p1', 'p2'] },
    { id: 'g2', name: '旧组二', collapsed: false, projectIds: ['p2', 'missing'] },
    { id: 'g-empty', name: '旧空组', collapsed: true, projectIds: [] },
  ], pinnedWorkspaces: [] },
};
const api = new Proxy({
  projects: async () => { calls.push(['GET projects']); return clone(server.projects); },
  workspaces: async () => { calls.push(['GET workspaces']); return clone(server.workspaces); },
  projectLayout: async () => { calls.push(['GET layout']); return clone(server.layout); },
  allTerminals: async () => [],
  createProject: async body => {
    calls.push(['createProject', clone(body)]);
    const p = { ...project('new-project'), ...body }, ws = workspace('new-default', p.id);
    server.projects.push(p); server.workspaces.push(ws); return { project: clone(p), workspace: clone(ws) };
  },
  createWorkspace: async body => {
    calls.push(['createWorkspace', clone(body)]);
    const ws = { ...workspace('new-workspace', body.projectId), name: body.name };
    server.workspaces.push(ws); return clone(ws);
  },
  setWorkspacePinned: async (id, pinned) => {
    calls.push(['pin', id, pinned]);
    server.layout.pinnedWorkspaces = pinned ? [...server.layout.pinnedWorkspaces, id]
      : server.layout.pinnedWorkspaces.filter(value => value !== id);
    return clone(server.layout);
  },
}, { get(target, key) {
  if (key in target) return target[key];
  throw new Error(`Unexpected API call: ${String(key)}`);
} });
const state = (await load('../js/state.js', {
  './api.js': { api, apiFor: () => api }, './caps.js': { boot: {} },
  './terminal-themes.js': { TERM_THEME_DEFAULTS: {} },
  './appearance-model.js': await import(new URL('web/js/appearance-model.js', root)),
  './settings-sync.js': await import(new URL('web/js/settings-sync.js', root)),
  './native-layout.js': { hydrateNativeLayout: () => ({ blocked: false }) },
})).namespace;
const app = state.app;
app.wsId = 'w1';
app.ui = { ctx: 'root:/repo/p1', contexts: { 'root:/repo/p1': {
  tabs: [{ id: 'original-tab', tree: { k: 'terminal', id: 'original-terminal' }, focus: 'terminal:original-terminal' }], active: 'original-tab',
} }, follow: {}, tags: ['会话标签'] };
app.terms.set('original-terminal', { id: 'original-terminal', sessionId: 'original-session' });
await state.refreshProjectViews();
const original = clone(server), originalUI = JSON.stringify(app.ui), originalTerms = [...app.terms];
const assertPreserved = () => {
  assert.deepEqual(server, original, 'render/reveal/refresh never mutates persisted entities or legacy groups');
  assert.deepEqual(clone(app.projects), original.projects.map(p => ({ ...p, hostID: 'self' })));
  assert.deepEqual(clone(app.workspaces), original.workspaces);
  assert.equal(app.wsId, 'w1'); assert.equal(JSON.stringify(app.ui), originalUI);
  assert.deepEqual([...app.terms], originalTerms, 'original terminal/session IDs and records stay intact');
};
let nextDialog;
const ui = {
  contextMenu: (_x, _y, items) => menus.push(items),
  modal: async options => {
    dialogs.push(options);
    assert.doesNotMatch(options.body.textContent, /项目组|旧组/);
    for (const node of walk(options.body)) {
      const id = node.getAttribute?.('id');
      if (id === 'np-name') node.value = '新项目';
      if (id === 'np-path') node.value = '/repo/new-project';
      if (id === 'nw-name') node.value = '新工作区';
    }
    const save = options.buttons.find(button => button.primary);
    assert.ok(save, 'production create dialog exposes its actual save action');
    const result = await save.onClick({ box: { querySelector: () => ({ disabled: false }) } });
    nextDialog?.(); nextDialog = null; return result;
  },
  toast() {}, toastError: (_prefix, error) => { throw error; },
};
const pinModule = (await load('../js/project-layout.js', {
  './state.js': state, './api.js': { apiFor: () => api }, './ui.js': ui,
  './project-layout-model.js': await import(new URL('web/js/project-layout-model.js', root)),
})).namespace;
const sidebarOverrides = {
  './bgtasks-model.js': await import(new URL('web/js/bgtasks-model.js', root)),
  './bgtasks.js': { bgTasks: () => [] },
  './state.js': state, './api.js': { api, apiFor: () => api }, './ui.js': ui,
  './hosts.js': { hostViews: () => [view], hostView: () => view },
  './project-layout-model.js': await import(new URL('web/js/project-layout-model.js', root)),
  './project-layout.js': pinModule,
  './workspace-lineage-model.js': await import(new URL('web/js/workspace-lineage-model.js', root)),
  './contexts.js': { focusPaths: ws => ws.roots.map(root => root.path), repoHintFolders: () => [] },
  './manual-agents.js': { unmanagedAgents: () => [] },
  './git-op-model.js': { opsOf: () => [] }, './sparse-model.js': { sparseRoots: () => [] },
  './workspace-notes-model.js': { hasDetails: () => false }, './terminals.js': { sshDrops: () => [] },
  './repo-import.js': { repoImportPanel: ({ path, onMode }) => {
    onMode('existing'); return { mode: 'existing', paths: () => [path.value], dispose() {} };
  } },
};
async function mount() {
  const module = await load('../js/sidebar.js', sidebarOverrides);
  const el = new Element('aside');
  module.namespace.initSidebar(el, {
    pick: (id, _ctx, host) => { picks.push([id, host]); app.wsId = id; }, workspacesChanged() {},
  });
  const tree = el.querySelector('.sb-tree');
  const render = () => { module.namespace.render(); return tree; };
  return { ...module.namespace, el, tree, draw: render };
}
let sidebar = await mount();
const ids = (tree, cls) => tree.querySelectorAll('.' + cls).map(row => row.dataset.id);
let projectOrder = ['p1', 'p2', 'p3', 'p4'];
const assertFlat = tree => {
  assert.equal(tree.querySelectorAll('.project-group-row').length, 0);
  assert.doesNotMatch(tree.textContent, /旧组一|旧组二|旧空组|项目组/);
  assert.deepEqual(ids(tree, 'project-row'), projectOrder.map(id => 'project:' + id));
  for (const row of tree.querySelectorAll('.project-row')) assert.equal(row.getAttribute('aria-level'), '1');
  for (const row of tree.querySelectorAll('.ws-row')) assert.equal(row.getAttribute('aria-level'), '2');
};
assertFlat(sidebar.draw());
assert.deepEqual(ids(sidebar.tree, 'ws-row'), ['ws:w1', 'ws:w3'], 'only the independently collapsed project hides its own workspace');
assert.equal(sidebar.tree.querySelectorAll('.ws-row').find(row => row.dataset.ws === 'w1').getAttribute('aria-selected'), 'true');
assert.deepEqual(storageWrites, [], 'rendering old collapsed groups writes no user state');
assertPreserved();
console.log('PASS legacy multiple/collapsed/empty groups + ungrouped projects, saved order, selection, entity IDs and session/tab preservation');

for (const row of sidebar.tree.querySelectorAll('.project-row')) {
  row._menu(0, 0);
  assert.ok(menus.at(-1).some(item => item.label === '新建工作区…'));
  assert.ok(!menus.at(-1).some(item => /项目组|移动到|移出/.test(item.label || '')));
}
assert.ok(!walk(sidebar.el).some(node => /项目组/.test(node.title || node.getAttribute?.('aria-label') || '')));
console.log('PASS actual header and project menus expose project/workspace creation with no group operations');

// Legacy no-group layouts use the same order, including empty projects.
app.projectLayout = { pinnedWorkspaces: [] };
projectOrder = ['p3', 'p1', 'p2', 'p4'];
assertFlat(sidebar.draw());
assertPreserved();
await state.refreshProjectViews();
projectOrder = ['p1', 'p2', 'p3', 'p4'];
assertFlat(sidebar.draw());
assertPreserved();
sidebar = await mount();
assertFlat(sidebar.draw());
assert.deepEqual(ids(sidebar.tree, 'ws-row'), ['ws:w1', 'ws:w3']);
assert.equal(sidebar.tree.querySelectorAll('.project-row').find(row => row.dataset.id === 'project:p2').getAttribute('aria-expanded'), 'false');
assertPreserved();
console.log('PASS no-group old layout, authoritative refresh and fresh module reload retain selection, project/workspace expansion and custom order');

// Revealing a project previously hidden by a legacy group makes no group write.
sidebar.revealWorkspace('w1');
assertPreserved();
sidebar.revealWorkspace('w2');
assertFlat(sidebar.draw());
assert.deepEqual(ids(sidebar.tree, 'ws-row'), ['ws:w1', 'ws:w2', 'ws:w3']);
assert.deepEqual(server.layout.groups, original.layout.groups);
assert.ok(storageWrites.every(key => /loom\.sidebar\.(projects|workspaces)\.collapsed/.test(key)));
const input = sidebar.el.querySelector('input');
input.value = '工作区w2'; input.dispatch('input');
assert.deepEqual(ids(sidebar.tree, 'project-row'), ['project:p2']);
assert.deepEqual(ids(sidebar.tree, 'ws-row'), ['ws:w2']);
sidebar.revealWorkspace('w1');
assert.equal(input.value, ''); assertFlat(sidebar.draw());
assertPreserved();
console.log('PASS reveal/search reaches grouped workspace directly and only changes existing project/workspace collapse records');

// Pinning still updates only pin membership; old group bytes survive the reply.
const pins = pinModule.workspacePinItems(app.workspaces.find(ws => ws.id === 'w1'));
await pins[0].onClick();
assert.deepEqual(server.layout.groups, original.layout.groups);
assertFlat(sidebar.draw());
assert.equal(sidebar.tree.querySelectorAll('.pinned-ws-row').length, 1);
assert.equal(sidebar.tree.querySelectorAll('.ws-card').length, original.workspaces.length);
await pinModule.workspacePinItems(app.workspaces.find(ws => ws.id === 'w1'))[0].onClick();
assertPreserved();
console.log('PASS pin/unpin preserves legacy groups and original workspace rows/counts');

const remoteModule = await load('../js/sidebar.js', sidebarOverrides, '\nexport { renderProjects };');
const remoteTree = new Element('div'), remoteRows = [];
remoteModule.namespace.renderProjects({ view: { ...view, id: 'remote', kind: 'remote' }, focused: false,
  projects: clone(server.projects), workspaces: clone(server.workspaces) },
{ multi: true, needle: '', activeFilter: 'all', out: remoteRows, currentAgent: null, nextGroups: new Map(), drawnItems: [], cards: new Map(), previewSyncs: [] });
for (const node of remoteRows) if (node._sidebarChildren) node.replaceChildren(...node._sidebarChildren);
remoteTree.append(...remoteRows);
assert.deepEqual(ids(remoteTree, 'project-row'), ['p3', 'p1', 'p2', 'p4'].map(id => 'project:remote:' + id));
assert.equal(remoteTree.querySelectorAll('.project-group-row').length, 0);
assert.deepEqual(ids(remoteTree, 'ws-row'), ['w3', 'w1', 'w2'].map(id => 'ws:remote:' + id));
assertPreserved();
console.log('PASS shared multi-host renderer keeps host-qualified project/workspace IDs and direct project access');

await sidebar.newProject();
assert.equal(dialogs.at(-1).title, '新建项目');
assert.deepEqual(calls.find(call => call[0] === 'createProject')[1], { name: '新项目', path: '/repo/new-project' });
assert.equal(picks.at(-1)[0], 'new-default');
projectOrder.push('new-project');
assertFlat(sidebar.draw());
assert.equal(app.projects.length, original.projects.length + 1);
assert.equal(app.workspaces.length, original.workspaces.length + 1);
assert.ok(ids(sidebar.tree, 'ws-row').includes('ws:new-default'));
await sidebar.newWorkspace('p1');
assert.equal(dialogs.at(-1).title, '新建工作区');
assert.deepEqual(calls.find(call => call[0] === 'createWorkspace')[1], { projectId: 'p1', name: '新工作区' });
assert.equal(picks.at(-1)[0], 'new-workspace');
assertFlat(sidebar.draw());
assert.equal(app.workspaces.length, original.workspaces.length + 2);
const newRow = sidebar.tree.querySelectorAll('.ws-row').find(row => row.dataset.ws === 'new-workspace');
assert.equal(newRow.getAttribute('aria-selected'), 'true');
assert.equal(newRow.getAttribute('aria-level'), '2');
assert.deepEqual(server.projects.slice(0, original.projects.length), original.projects);
assert.deepEqual(server.workspaces.slice(0, original.workspaces.length), original.workspaces);
assert.deepEqual(server.layout, original.layout);
assert.equal(JSON.stringify(app.ui), originalUI);
assert.deepEqual([...app.terms], originalTerms);
assert.ok(calls.every(call => /^(GET |createProject|createWorkspace|pin)/.test(call[0])));
console.log('PASS production create project/default workspace and create workspace dialogs land under the project; existing data and IDs remain unchanged');
