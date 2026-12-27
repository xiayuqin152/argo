import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

// Production workspace actions and their real main.js list-change callback run
// in a private VM. Only transport, modal wiring and navigation are substituted.
const root = process.env.ARGO_WORKSPACE_MUTATION_SOURCE || fileURLToPath(new URL('../../../', import.meta.url));
const source = file => fs.readFileSync(path.join(root, 'web/js', file), 'utf8');
function slice(file, start, end) {
  const text = source(file), from = text.indexOf(start), to = end ? text.indexOf(end, from) : text.length;
  assert.ok(from >= 0 && to > from, `${file}: ${start}`);
  return text.slice(from, to);
}
function evaluate(code, sandbox) { vm.runInContext(code, sandbox); }
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };
const flush = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
function eventBus() {
  const listeners = new Map(), emitted = [];
  return {
    emitted,
    on(name, fn) { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); return () => {}; },
    emit(name, value) { emitted.push({ name, value }); for (const fn of listeners.get(name) || []) fn(value); },
  };
}
function mainWorkspacesChanged(app, activeHostID, bus) {
  const body = slice('main.js', 'workspacesChanged: (w, removed) => {', '\n  },').replace('workspacesChanged:', 'const workspacesChanged =');
  const sandbox = vm.createContext({
    app, bus,
    agents: { syncWorkspaces() {} },
    switchWorkspace: id => { app.wsId = id; bus.emit('workspace'); },
    applyLayout() {}, sidebar: { render() {} },
  });
  evaluate(body + '\n}\nthis.changed = workspacesChanged;', sandbox);
  return sandbox.changed;
}

function renameFixture() {
  const request = deferred(), bus = eventBus();
  const app = { workspaces: [], wsId: null };
  let host = 'A';
  const calls = { api: [], focus: 0, errors: [] };
  const sandbox = vm.createContext({
    app, bus, activeHostID: () => host, hostFocused: id => id === host,
    apiFor: hostID => ({ updateWorkspace: (id, body) => { calls.api.push({ hostID, id, body }); return request.promise; } }),
    treeEl: { querySelector: () => null }, CSS: { escape: value => value },
    hooks: { workspacesChanged: mainWorkspacesChanged(app, () => host, bus) },
    focusWorkspaceRow: () => { calls.focus++; }, render() {}, errorLine: String,
    toastError: (...args) => calls.errors.push(args),
  });
  evaluate(slice('sidebar.js', 'async function commitWorkspaceRename(', 'export function renameWorkspace(') + '\nthis.commit = commitWorkspaceRename;', sandbox);
  const ws = { id: 'w1', name: 'old A', hostID: 'A' };
  const draft = { id: ws.id, hostID: 'A', value: 'new A', saving: false, error: '' };
  sandbox.renaming = draft;
  const done = sandbox.commit(ws, draft);
  return { app, bus, calls, request, done, ws, draft, sandbox, setHost: id => { host = id; } };
}

for (const crossHost of [false, true]) test(`rename success is scoped metadata, not navigation (crossHost=${crossHost})`, async () => {
  const f = renameFixture();
  await flush();
  const current = { id: 'w2', name: 'current', hostID: crossHost ? 'B' : 'A' };
  f.app.workspaces = [f.ws, current]; f.app.wsId = current.id;
  if (crossHost) f.setHost('B');
  f.request.resolve({ id: 'w1', name: 'new A' });
  await f.done;
  assert.equal(f.ws.name, 'new A');
  assert.equal(f.app.wsId, 'w2');
  assert.equal(current.name, 'current');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 0, 'an old rename cannot close surfaces owned by the current workspace');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace-updated').length, crossHost ? 0 : 1);
  assert.equal(f.calls.focus, 0);
});

function createFixture() {
  const bus = eventBus(), elements = [], calls = { api: [], picks: [], toasts: [], catalogs: [], status: [] };
  const project = { id: 'p1', name: 'Project A', hostID: 'A' };
  const original = { id: 'old', name: 'Old A', hostID: 'A', projectId: project.id };
  const app = { projects: [project], workspaces: [original], wsId: original.id, ws: original };
  const catalogs = new Map([['A', { projects: [project], workspaces: [original] }]]);
  let host = 'A', options = null, request = null;
  const sandbox = vm.createContext({
    app, bus, activeHostID: () => host, hostFocused: id => id === host,
    navigationIntent: () => () => true,
    h: (tag, props, ...children) => {
      const el = { tag, ...(props && typeof props === 'object' ? props : {}), children, textContent: '', disabled: false };
      elements.push(el); return el;
    },
    modal: value => { options = value; return value.dialog.promise; },
    newProject: () => { throw new Error('unexpected project creation'); },
    newWorkspaceStatusHint: () => '', showError() {},
    apiFor: hostID => ({ createWorkspace: body => { calls.api.push({ hostID, body }); return request.promise; } }),
    hooks: {
      workspacesChanged: mainWorkspacesChanged(app, () => host, bus),
      pick: (...args) => { calls.picks.push(args); app.wsId = args[0]; bus.emit('workspace'); },
    },
    revealWorkspace() {}, render() {}, setTimeout: () => 1,
    toast: (text, kind, options) => calls.toasts.push({ text, kind, options }), toastError() {},
    setWorkspaceStatus: async (ws, status, hostID) => { calls.status.push({ ws, status, hostID }); },
    catalogOf: id => catalogs.get(id) || null,
    noteCatalog: (hostID, projects, workspaces) => { catalogs.set(hostID, { projects, workspaces }); calls.catalogs.push({ hostID, projects, workspaces }); },
  });
  evaluate(slice('sidebar.js', 'function saveButton(', 'const ADD_HOST ='), sandbox);
  evaluate(slice('sidebar.js', 'const FRESH_MS =', 'export async function newProject('), sandbox);
  evaluate(slice('sidebar.js', 'export async function newWorkspace(').replace('export ', '') + '\nthis.create = newWorkspace;', sandbox);
  async function start() {
    const dialog = deferred(); request = deferred();
    sandbox.modal = value => { options = value; return dialog.promise; };
    const pending = sandbox.create(project.id);
    elements.find(el => el.id === 'nw-name').value = 'Created A';
    const button = { disabled: false };
    const saving = options.buttons.at(-1).onClick({ box: { querySelector: () => button } });
    await flush();
    return { dialog, saving, pending, options: () => options };
  }
  return { app, bus, calls, catalogs, start, sandbox, setHost: id => { host = id; }, result: () => request };
}

test('ordinary foreground creation still opens the created workspace', async () => {
  const f = createFixture(), op = await f.start();
  const created = { id: 'created', name: 'Created A', projectId: 'p1' };
  f.result().resolve(created); op.dialog.resolve(created);
  await op.saving; await op.pending;
  assert.equal(f.calls.api[0].hostID, 'A');
  assert.ok(f.app.workspaces.some(w => w.id === created.id));
  assert.equal(f.calls.picks.length, 1);
  assert.equal(f.calls.picks[0][0], created.id);
  assert.equal(f.calls.picks[0][1], null);
});

test('background creation refreshes the list without emitting a newer workspace navigation', async () => {
  const f = createFixture(), op = await f.start();
  op.dialog.resolve(null); await op.pending;
  f.app.wsId = 'old';
  const created = { id: 'created', name: 'Created A', projectId: 'p1' };
  f.result().resolve(created); await op.saving;
  await op.options().onLate(created, { background: true });
  assert.ok(f.app.workspaces.some(w => w.id === created.id));
  assert.equal(f.calls.picks.length, 0);
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 0);
});

test('late creation cannot contaminate the next host and its toast opens the source host', async () => {
  const f = createFixture(), op = await f.start();
  op.dialog.resolve(null); await op.pending;
  const foreign = { id: 'foreign', name: 'Workspace B', hostID: 'B' };
  f.setHost('B'); f.app.projects = [{ id: 'p2', name: 'Project B', hostID: 'B' }]; f.app.workspaces = [foreign]; f.app.wsId = foreign.id;
  const created = { id: 'created', name: 'Created A', projectId: 'p1' };
  f.result().resolve(created); await op.saving;
  await op.options().onLate(created, { background: true });
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['foreign']);
  assert.equal(f.app.wsId, 'foreign');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 0);
  assert.ok(f.catalogs.get('A').workspaces.some(w => w.id === created.id && w.hostID === 'A'));
  const notice = f.calls.toasts.find(t => t.options?.action);
  assert.ok(notice);
  notice.options.action.run();
  assert.equal(f.calls.picks.length, 1);
  assert.deepEqual(f.calls.picks[0].slice(0, 3), [created.id, null, 'A']);
});

test('a stale foreground newWorkspace receipt cannot override a later selection', async () => {
  const f = createFixture();
  // Make the navigation generation controllable, mirroring navigation.js.
  let generation = 0;
  f.sandbox.navigationIntent = () => { const mine = generation; return () => mine === generation; };
  const op = await f.start(); // the create click captures generation 0
  // While the create request is pending the user moves to another workspace.
  generation++;
  f.app.wsId = 'later-A';
  const created = { id: 'created', name: 'Created A', projectId: 'p1' };
  f.result().resolve(created); op.dialog.resolve(created);
  await op.saving; await op.pending;
  assert.ok(f.app.workspaces.some(w => w.id === created.id), 'the workspace is still listed');
  assert.equal(f.app.wsId, 'later-A', 'the stale receipt must not auto-open over the later selection');
  assert.equal(f.calls.picks.length, 0);
  // The stale foreground receipt degrades to the same explicit-open notice as a background one.
  const notice = f.calls.toasts.find(t => t.options?.action);
  assert.ok(notice);
  notice.options.action.run();
  assert.equal(f.calls.picks.length, 1);
  assert.deepEqual(f.calls.picks[0].slice(0, 3), [created.id, null, 'A']);
});

function deleteFixture({ planPending = false, terminals = [] } = {}) {
  const plan = deferred(), removal = deferred(), bus = eventBus();
  const calls = { confirms: 0, deletes: [], writes: [], toasts: [], errors: [], catalogs: [] };
  const app = { workspaces: [], wsId: null };
  const catalogs = new Map();
  let host = 'A', navigation = 0;
  const sandbox = vm.createContext({
    app, bus, activeHostID: () => host, hostFocused: id => id === host,
    navigationIntent: () => { const mine = navigation; return () => mine === navigation; },
    apiFor: hostID => ({
      deletePlan: async () => planPending ? plan.promise : { token: 'plan', terminals },
      deleteWorkspace: (id, options) => { calls.deletes.push({ hostID, id, options }); return removal.promise; },
    }),
    confirmDialog: async () => { calls.confirms++; return true; },
    deleteText: name => ({ title: `Delete ${name}`, body: '', ok: 'Delete' }),
    deleteNotices: () => [], closedRecords: value => value.terminals.map(id => ({ id, kind: 'shell' })),
    ApiError: class ApiError extends Error {},
    toast: (...args) => calls.toasts.push(args), toastError: (...args) => calls.errors.push(args),
    hooks: { workspacesChanged: mainWorkspacesChanged(app, () => host, bus) },
    readClosed: () => [], writeClosed: (list, ws, hostID = host) => calls.writes.push({ list, ws, hostID }),
    recordClosed: (list, rec) => [...list, rec], newClosedId: () => 'batch',
    catalogOf: id => catalogs.get(id) || null,
    noteCatalog: (hostID, projects, workspaces) => { catalogs.set(hostID, { projects, workspaces }); calls.catalogs.push({ hostID, projects, workspaces }); },
  });
  evaluate(slice('terminals.js', 'export function recordClosedTerminals(', '// By entry id:').replace('export ', ''), sandbox);
  evaluate(slice('sidebar.js', 'async function deleteWorkspace(', '// 恢复已删除的工作区') + '\nthis.remove = deleteWorkspace;', sandbox);
  return {
    app, bus, calls, catalogs, plan, removal, sandbox,
    remove: ws => sandbox.remove(ws), setHost: id => { host = id; }, navigate: () => { navigation++; },
    seedCatalog: (hostID, workspaces) => catalogs.set(hostID, { projects: [], workspaces }),
  };
}

test('a delete-plan response after a host switch cannot open its stale confirmation', async () => {
  const f = deleteFixture({ planPending: true });
  const done = f.remove({ id: 'w1', name: 'Workspace A', hostID: 'A' });
  f.setHost('B'); f.navigate(); f.plan.resolve({ token: 'plan', terminals: [] });
  await flush(); f.removal.resolve({}); await done;
  assert.equal(f.calls.confirms, 0);
  assert.equal(f.calls.deletes.length, 0);
});

test('a delete-plan response after a same-host workspace navigation cannot open its stale confirmation', async () => {
  const f = deleteFixture({ planPending: true });
  f.app.wsId = 'w1';
  const done = f.remove({ id: 'w1', name: 'Workspace A', hostID: 'A' });
  f.app.wsId = 'w2'; f.navigate(); f.plan.resolve({ token: 'plan', terminals: [] });
  await flush(); f.removal.resolve({}); await done;
  assert.equal(f.calls.confirms, 0);
  assert.equal(f.calls.deletes.length, 0);
});

test('late delete success preserves the next host and writes closed records to the source host', async () => {
  const f = deleteFixture({ terminals: ['terminal-A'] });
  f.app.workspaces = [{ id: 'w1', name: 'Workspace A', hostID: 'A' }]; f.app.wsId = 'w1';
  f.seedCatalog('A', [...f.app.workspaces, { id: 'child', parentId: 'w1', hostID: 'A' }]);
  const done = f.remove(f.app.workspaces[0]); await flush();
  const foreign = [{ id: 'w1', name: 'Same ID on B', hostID: 'B' }, { id: 'w2', name: 'Other B', hostID: 'B' }];
  f.setHost('B'); f.navigate(); f.app.workspaces = [...foreign]; f.app.wsId = 'w1';
  f.removal.resolve({}); await done;
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['w1', 'w2']);
  assert.equal(f.app.wsId, 'w1');
  assert.equal(f.calls.writes.length, 1);
  assert.equal(f.calls.writes[0].hostID, 'A');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 0);
  const deleted = f.bus.emitted.filter(e => e.name === 'workspace-deleted');
  assert.equal(deleted.length, 1);
  assert.equal(deleted[0].value.hostID, 'A');
  assert.equal(deleted[0].value.wsID, 'w1');
  assert.equal(f.catalogs.get('A').workspaces.some(w => w.id === 'w1'), false);
  assert.equal(f.catalogs.get('A').workspaces.find(w => w.id === 'child')?.parentId, '');
});

test('deleting a non-current workspace does not emit a current-workspace identity change', async () => {
  const f = deleteFixture();
  f.app.workspaces = [{ id: 'w1', name: 'Delete A', hostID: 'A' }, { id: 'w2', name: 'Current A', hostID: 'A' }]; f.app.wsId = 'w2';
  const done = f.remove(f.app.workspaces[0]); await flush(); f.removal.resolve({}); await done;
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['w2']);
  assert.equal(f.app.wsId, 'w2');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 0);
});

test('ordinary deletion of the current workspace still selects the remaining one', async () => {
  const f = deleteFixture();
  f.app.workspaces = [{ id: 'w1', name: 'Delete A', hostID: 'A' }, { id: 'w2', name: 'Next A', hostID: 'A' }]; f.app.wsId = 'w1';
  const done = f.remove(f.app.workspaces[0]); await flush(); f.removal.resolve({}); await done;
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['w2']);
  assert.equal(f.app.wsId, 'w2');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 1);
});

test('a real confirm interaction keeps its intent so a 409 re-shows the refreshed plan', async () => {
  const f = deleteFixture();
  f.app.workspaces = [{ id: 'w1', name: 'Workspace A', hostID: 'A' }]; f.app.wsId = 'w1';
  const confirmOpts = [];
  // Mirror the production capture-phase listener in main.js: a trusted confirm
  // pointer/key interaction begins a newer navigation only when the dialog's
  // backdrop does not own a living intent.
  f.sandbox.confirmDialog = async (title, body, opts) => {
    confirmOpts.push(opts);
    if (!opts.navigationIntent?.()) f.navigate();
    return true;
  };
  const freshPlan = { token: 'plan-2', terminals: [] };
  let attempt = 0;
  f.sandbox.apiFor = hostID => ({
    deletePlan: async () => ({ token: 'plan-1', terminals: [] }),
    deleteWorkspace: async id => {
      attempt++;
      if (attempt === 1) {
        const e = new f.sandbox.ApiError('conflict');
        e.status = 409; e.body = { plan: freshPlan };
        throw e;
      }
      return {};
    },
  });
  const done = f.remove(f.app.workspaces[0]);
  await flush(); await done;
  assert.equal(attempt, 2, 'the delete retries with the plan returned by the 409');
  assert.equal(confirmOpts.length, 2, 'the refreshed plan is re-confirmed instead of returning early');
  assert.equal(confirmOpts[1].navigationIntent, confirmOpts[0].navigationIntent, 'both confirms share the one operation intent');
  assert.equal(f.app.workspaces.some(w => w.id === 'w1'), false, 'the retried delete still removes the workspace');
});

// Exercise the shared production metadata receiver in addition to each actual
// mutation caller. Transport and rendering remain private to these fixtures.
function receiveMetadata(f) {
  f.app.ui = { ctx: null };
  Object.defineProperty(f.app, 'ws', { configurable: true, get() { return this.workspaces.find(w => w.id === this.wsId) || null; } });
  const calls = { refreshes: 0 };
  const sandbox = vm.createContext({
    app: f.app, bus: f.bus, activeHostID: f.sandbox.activeHostID,
    sidebar: { render() {} }, contextExists: (_ws, ctx) => !!ctx,
    firstContext: () => null, switchContext() {}, saveUiNow() {},
    term: { showContext() {} }, refreshGit: () => { calls.refreshes++; },
    agents: { rescheduleAttention() {} },
  });
  evaluate(slice('main.js', "bus.on('workspace-updated',", 'let authShown = false;'), sandbox);
  return calls;
}

function metadataAction(kind, f, ws) {
  const request = deferred(), sandbox = f.sandbox, original = sandbox.apiFor;
  sandbox.apiFor = hostID => ({ ...original(hostID),
    updateWorkspace: () => request.promise,
    setWorkspaceStatus: () => request.promise,
    setWorkspaceParent: () => request.promise,
  });
  let pending;
  if (kind === 'focus') {
    evaluate(slice('sidebar.js', 'async function updateWorkspaceFocus(', '// Explicit "关注仓库" picker:'), sandbox);
    pending = sandbox.updateWorkspaceFocus(ws, ['/private/project']);
  } else if (kind === 'status') {
    Object.assign(sandbox, { writes: new Map(), isWorkspaceStatus: s => s === 'doing',
      normalizeWorkspaceStatus: s => s || '', workspaceStatusLabel: s => s });
    evaluate(slice('workspace-status.js', 'export async function setWorkspaceStatus(').replace('export ', ''), sandbox);
    pending = sandbox.setWorkspaceStatus(ws, 'doing');
  } else {
    sandbox.navigation = { reveal() {} };
    evaluate(slice('workspace-lineage.js', 'async function saveParent(', '\nfunction chooseParent('), sandbox);
    pending = sandbox.saveParent(ws, 'parent', 'A');
  }
  return { request, pending };
}

for (const kind of ['focus', 'status', 'lineage']) test(`metadata receipt: ${kind} after confirmed deletion keeps the workspace absent`, async t => {
  const f = deleteFixture(), ws = { id: 'w1', name: 'Deleting A', hostID: 'A' };
  f.app.workspaces = [ws, { id: 'w2', name: 'Survivor A', hostID: 'A' }]; f.app.wsId = ws.id;
  receiveMetadata(f);
  const updating = metadataAction(kind, f, ws);
  await flush();
  const deleting = f.remove(ws); await flush();
  assert.equal(f.calls.deletes.length, 1, 'the confirmed DELETE still executes');
  f.removal.resolve({}); await deleting;
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['w2']);
  updating.request.resolve({ ...ws, name: 'Late metadata A', status: 'doing', parentId: 'parent' });
  await updating.pending; await flush();
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['w2'], `${kind} metadata must not recreate a deleted identity`);
  assert.equal(f.app.workspaces[0].name, 'Survivor A');
  assert.equal(f.app.wsId, 'w2');
  assert.equal(f.bus.emitted.filter(e => e.name === 'workspace').length, 1);
  assert.equal(f.calls.writes.length, 0);
  t.diagnostic('cleanup: no native timers, Workers or child processes; private mutation Promises awaited');
});

test('metadata receipt: host ABA, newer selection and explicit create/restore retain their contracts', async t => {
  const r = renameFixture(), later = { id: 'w2', name: 'Later A', hostID: 'A' };
  t.after(async () => { r.request.resolve({ id: 'w1', name: 'Renamed A' }); await r.done; });
  r.app.workspaces = [r.ws, later]; r.app.wsId = later.id;
  const receiver = receiveMetadata(r);
  evaluate(source('navigation.js').replaceAll('export ', ''), r.sandbox);
  const oldIntent = r.sandbox.navigationIntent();
  r.setHost('B'); r.sandbox.beginNavigation();
  const foreign = { id: 'w1', name: 'Same ID B', hostID: 'B' };
  r.app.workspaces = [foreign]; r.app.wsId = foreign.id;
  r.bus.emit('workspace-updated', { ws: { ...r.ws, name: 'Metadata A' } });
  assert.equal(r.app.workspaces[0], foreign, 'another host with the same id keeps its record');
  r.setHost('A'); r.sandbox.beginNavigation();
  r.app.workspaces = [r.ws, later]; r.app.wsId = later.id;
  r.request.resolve({ id: 'w1', name: 'Renamed A' }); await r.done;
  assert.equal(oldIntent(), false, 'returning to A does not revive the old navigation intent');
  assert.equal(r.app.workspaces[0].name, 'Renamed A');
  assert.equal(r.app.wsId, later.id);
  assert.equal(r.bus.emitted.filter(e => e.name === 'workspace').length, 0);
  r.app.wsId = 'w1'; r.app.ui.ctx = 'kept-context';
  r.bus.emit('workspace-updated', { ws: { id: 'w1', name: 'Current metadata' } });
  assert.equal(r.app.ws.name, 'Current metadata');
  assert.equal(r.app.ui.ctx, 'kept-context');
  assert.equal(receiver.refreshes, 1);
  r.bus.emit('workspace-updated', { ws: { id: 'missing', name: 'Metadata without an identity' } });
  assert.equal(r.app.workspaces.length, 2);
  assert.equal(r.bus.emitted.filter(e => e.name === 'workspace').length, 0);

  const c = createFixture(); receiveMetadata(c);
  const op = await c.start(), created = { id: 'created', name: 'Created A', projectId: 'p1' };
  c.result().resolve(created); op.dialog.resolve(created); await op.saving; await op.pending;
  assert.equal(c.app.wsId, created.id);
  assert.equal(c.app.workspaces.filter(w => w.id === created.id).length, 1);
  const rows = [], restored = { id: 'restored', name: 'Restored A', projectId: 'p1', hostID: 'A' };
  c.sandbox.h = (tag, props, ...children) => {
    const el = { tag, ...(props || {}), children, append(...items) { children.push(...items); } };
    if (props?.onclick) rows.push(el);
    return el;
  };
  Object.assign(c.sandbox, {
    deletedRow: () => ({ title: restored.name, detail: 'private backup', restorable: true }),
    whenText: () => '', timeTag: () => ({}),
    apiFor: hostID => ({ deletedWorkspaces: async () => [{ name: 'backup-A' }], restoreWorkspace: async name => {
      assert.equal(hostID, 'A'); assert.equal(name, 'backup-A'); return { workspace: restored, warnings: [] };
    } }),
    modal: opts => { opts.init({ close() {} }); },
  });
  evaluate(slice('sidebar.js', 'export async function openDeletedWorkspaces(', '// A small on-demand activity').replace('export ', ''), c.sandbox);
  await c.sandbox.openDeletedWorkspaces(); await rows[0].onclick();
  assert.equal(c.app.wsId, restored.id);
  assert.equal(c.app.workspaces.filter(w => w.id === restored.id).length, 1);
  for (const kind of ['focus', 'status', 'lineage']) {
    const updating = metadataAction(kind, c, c.app.ws);
    updating.request.resolve({ ...c.app.ws, name: `Live ${kind}`, ...(kind === 'status' ? { status: 'doing' } : {}), parentId: 'parent' });
    await updating.pending;
    assert.equal(c.app.ws.name, `Live ${kind}`);
    assert.equal(c.app.workspaces.length, 3);
  }
  assert.equal(c.bus.emitted.filter(e => e.name === 'workspace').length, 2, 'only explicit create and restore change identity');
  t.diagnostic('cleanup: foreground create/restore have no highlight timers; no Workers/children; private requests awaited');
});

// Project creation and deleted-workspace restoration use the real openWorkspace
// wiring. These five scout cases keep their original assertions byte-for-byte.
function ownerNavigation(app, toasts) {
  let host = 'A', sequence = 0;
  const calls = { switches: [], hosts: [] };
  const valid = mine => () => mine === sequence;
  const beginNavigation = () => valid(++sequence);
  const navigationIntent = () => valid(sequence);
  const sandbox = vm.createContext({
    app, activeHostID: () => host, beginNavigation, navigationIntent,
    userMoved: false, cancelUncommittedMove() {},
    switchWorkspace: async (id, ctx, opts) => {
      calls.switches.push({ id, ctx, intent: opts.intent });
      if (!opts.intent()) return false;
      app.wsId = id; return true;
    },
    focusHost: async (hostID, { ws, intent }) => {
      calls.hosts.push({ hostID, ws, intent });
      if (!intent()) return false;
      host = hostID; if (ws) app.wsId = ws; return true;
    },
    toast: (...args) => toasts.push(args),
  });
  evaluate(slice('main.js', 'async function openWorkspace(', 'async function focusHost('), sandbox);
  sandbox.dismissPanel = () => {};
  const arrow = slice('main.js', 'pick: (wsId, ctx, hostID, opts) =>', '\n  prefetch:').trim().replace(/^pick:\s*/, '').replace(/,$/, '');
  evaluate(`this.pick = ${arrow};`, sandbox);
  return { sandbox, calls, activeHostID: () => host };
}

function ownerDom() {
  const elements = [];
  const h = (tag, props, ...children) => {
    const listeners = new Map();
    const el = {
      tag, ...(props && typeof props === 'object' ? props : {}), children: [], textContent: '', disabled: false,
      replaceChildren(...next) { el.children = next; }, append(...next) { el.children.push(...next); },
      setAttribute(name, value) { el[name] = value; },
      addEventListener(name, fn) { listeners.set(name, fn); },
      async fire(name) { return listeners.get(name)?.({ target: el }); },
    };
    if (children.length) el.children = children;
    elements.push(el); return el;
  };
  return { h, elements };
}

function projectOwnerFixture() {
  const app = { workspaces: [{ id: 'current-A', hostID: 'A' }], projects: [], wsId: 'current-A' };
  const toasts = [], nav = ownerNavigation(app, toasts), { sandbox } = nav;
  const { h, elements } = ownerDom();
  const request = deferred(), dialog = deferred();
  const views = [{ id: 'A', name: 'Host A', online: true, kind: 'local' }, { id: 'B', name: 'Host B', online: true, kind: 'remote' }];
  const calls = { api: [], changed: 0, catalogs: [], renders: 0, disposed: 0 };
  let options = null, importMode = 'existing';
  Object.assign(sandbox, {
    h, icon: () => ({}), hostViews: () => views, hostView: id => views.find(v => v.id === id) || null,
    hostFocused: id => id === nav.activeHostID(),
    pageHostID: () => 'A', inNativeShell: () => false, stateText: () => 'online', hostAction() {}, ADD_HOST: '__add-host__',
    bus: { on: () => () => {} }, repoImportPanel: () => ({
      source: {}, body: {}, mode: importMode, separate: false,
      paths: () => ['/private/project'], reset() {}, dispose() { calls.disposed++; },
    }),
    pickFolder: async () => null, showError() {}, modal: value => { options = value; return dialog.promise; },
    apiFor: hostID => ({
      createProject: async body => { calls.api.push({ hostID, method: 'createProject', body }); return request.promise; },
      importRepositories: async body => { calls.api.push({ hostID, method: 'importRepositories', body }); return request.promise; },
    }),
    stampHost: (rows, hostID) => rows.map(row => ({ ...row, hostID })),
    appendCatalog: (hostID, project, workspace) => calls.catalogs.push({ hostID, project, workspace }),
    render: () => { calls.renders++; }, fresh: new Set(), FRESH_MS: 6000, setTimeout: () => 1,
    toast: (...args) => toasts.push(args), revealWorkspace() {},
  });
  sandbox.hooks = { pick: (...args) => sandbox.pick(...args), workspacesChanged: () => { calls.changed++; } };
  evaluate(slice('sidebar.js', 'function defaultProjectHost(', '// FT135-02'), sandbox);
  evaluate(slice('sidebar.js', 'function saveButton(', 'const ADD_HOST ='), sandbox);
  evaluate(slice('sidebar.js', 'export async function newProject(', 'export async function editProject(').replace('export ', '') + '\nthis.create = newProject;', sandbox);
  async function start(selectHost = '', mode = 'existing') {
    importMode = mode;
    const pending = sandbox.create({ hostID: 'A' });
    if (selectHost) {
      const select = elements.find(el => el.id === 'np-host');
      select.value = selectHost; await select.fire('change');
    }
    elements.find(el => el.id === 'np-name').value = 'Created project';
    const button = { disabled: false };
    const saving = options.buttons.at(-1).onClick({ box: { querySelector: () => button } });
    await flush();
    return { pending, saving, dialog, request, options: () => options };
  }
  return { app, nav, calls, elements, toasts, start };
}

test('newProject foreground receipt must not override a later workspace selection', async () => {
  const f = projectOwnerFixture(), op = await f.start();
  await f.nav.sandbox.pick('later-A', null, 'A');
  f.app.workspaces = [{ id: 'later-A', hostID: 'A' }];
  op.request.resolve({ project: { id: 'new-project', name: 'Created project' }, workspace: { id: 'new-workspace', name: 'Default' } });
  const result = await op.saving; op.dialog.resolve(result); await op.pending;
  assert.equal(f.calls.api[0].hostID, 'A');
  assert.equal(f.app.wsId, 'later-A', 'the old create completion must not start a newer navigation');
  assert.equal(f.nav.calls.switches.length, 1);
});

test('newProject background receipt keeps ABA selection and explicit toast opens the selector host', async () => {
  const f = projectOwnerFixture(), op = await f.start('B');
  assert.equal(f.calls.api[0].hostID, 'B');
  op.dialog.resolve(null); await op.pending;
  await f.nav.sandbox.pick('other-B', null, 'B');
  await f.nav.sandbox.pick('later-A', null, 'A');
  f.app.workspaces = [{ id: 'later-A', hostID: 'A' }];
  op.request.resolve({ project: { id: 'project-B', name: 'Created project' }, workspace: { id: 'workspace-B', name: 'Default' } });
  const result = await op.saving;
  await op.options().onLate(result, { background: true });
  assert.equal(f.app.wsId, 'later-A');
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['later-A']);
  assert.equal(f.calls.catalogs.length, 1);
  assert.equal(f.calls.catalogs[0].hostID, 'B');
  const notice = f.toasts.find(args => args[2]?.action);
  assert.ok(notice);
  await notice[2].action.run();
  assert.equal(f.app.wsId, 'workspace-B');
  assert.equal(f.nav.calls.hosts.at(-1).hostID, 'B');
});

function deletedOwnerFixture() {
  const app = { workspaces: [{ id: 'current-A', hostID: 'A' }], wsId: 'current-A' };
  const toasts = [], nav = ownerNavigation(app, toasts), { sandbox } = nav;
  const { h, elements } = ownerDom();
  const list = deferred(), restore = deferred();
  const calls = { list: [], restore: [], modals: 0, closes: 0, changed: 0, reveals: 0, errors: [], catalogs: [] };
  const catalogs = new Map([['A', { projects: [{ id: 'project-A', hostID: 'A' }], workspaces: [...app.workspaces] }]]);
  Object.assign(sandbox, {
    h, hostFocused: id => id === nav.activeHostID(),
    apiFor: hostID => ({
      deletedWorkspaces: async () => { calls.list.push(hostID); return list.promise; },
      restoreWorkspace: async name => { calls.restore.push({ hostID, name }); return restore.promise; },
    }),
    deletedRow: b => ({ title: b.name, detail: '/private/backup', restorable: true }),
    whenText: () => 'today', timeTag: () => ({}), copy() {},
    modal: value => { calls.modals++; value.init?.({ close: () => { calls.closes++; } }); },
    revealWorkspace: () => { calls.reveals++; }, toastError: (...args) => calls.errors.push(args),
    catalogOf: id => catalogs.get(id) || null,
    noteCatalog: (hostID, projects, workspaces) => {
      catalogs.set(hostID, { projects, workspaces }); calls.catalogs.push({ hostID, projects, workspaces });
    },
  });
  sandbox.hooks = {
    pick: (...args) => sandbox.pick(...args),
    workspacesChanged: () => { calls.changed++; },
  };
  evaluate(slice('sidebar.js', 'export async function openDeletedWorkspaces(', '// A small on-demand activity view').replace('export ', '') + '\nthis.openDeleted = openDeletedWorkspaces;', sandbox);
  return { app, nav, calls, elements, list, restore, catalogs, toasts, open: () => sandbox.openDeleted() };
}

test('deleted-list receipt after host ABA must not open the retired modal', async () => {
  const f = deletedOwnerFixture(), done = f.open();
  await f.nav.sandbox.pick('other-B', null, 'B');
  await f.nav.sandbox.pick('back-A', null, 'A');
  f.list.resolve([{ name: 'backup-A', restored: false }]);
  assert.equal(await done, false);
  assert.equal(f.calls.modals, 0);
});

for (const crossHost of [false, true]) test(`restore success must preserve the later selection (crossHost=${crossHost})`, async () => {
  const f = deletedOwnerFixture(), opened = f.open();
  f.list.resolve([{ name: 'backup-A', restored: false }]);
  assert.equal(await opened, true);
  const row = f.elements.find(el => el.role === 'listitem' && typeof el.onclick === 'function');
  const done = row.onclick();
  const host = crossHost ? 'B' : 'A', current = crossHost ? 'current-B' : 'later-A';
  await f.nav.sandbox.pick(current, null, host);
  f.app.workspaces = [{ id: current, hostID: host }];
  f.restore.resolve({ workspace: { id: 'restored-A', name: 'Restored A', projectId: 'project-A' }, warnings: [] });
  await done;
  assert.equal(f.calls.restore[0].hostID, 'A');
  assert.equal(f.calls.closes, 1);
  assert.deepEqual(
    { selected: f.app.wsId, listed: f.app.workspaces.map(w => w.id) },
    { selected: current, listed: crossHost ? [current] : [current, 'restored-A'] },
    'source-host list updates are allowed, but an old restore cannot navigate over the later choice',
  );
});

test('newProject foreground receipt with a living intent still opens the created workspace', async () => {
  const f = projectOwnerFixture(), op = await f.start();
  op.request.resolve({ project: { id: 'new-project', name: 'Created project' }, workspace: { id: 'new-workspace', name: 'Default' } });
  const result = await op.saving; op.dialog.resolve(result); await op.pending;
  assert.equal(f.app.wsId, 'new-workspace');
  assert.equal(f.nav.calls.switches.length, 1);
  assert.equal(f.nav.calls.switches[0].intent(), true);
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['current-A', 'new-workspace']);
});

test('newProject stale multi-import keeps explicit source-host toast', async () => {
  const f = projectOwnerFixture(), op = await f.start('', 'import');
  await f.nav.sandbox.pick('later-A', null, 'A');
  f.app.workspaces = [{ id: 'later-A', hostID: 'A' }];
  op.request.resolve({ created: [
    { project: { id: 'project-1', name: 'First' }, workspace: { id: 'workspace-1', name: 'Default 1' } },
    { project: { id: 'project-2', name: 'Second' }, workspace: { id: 'workspace-2', name: 'Default 2' } },
  ] });
  const result = await op.saving; op.dialog.resolve(result); await op.pending;
  assert.equal(f.calls.api[0].method, 'importRepositories');
  assert.equal(f.calls.api[0].hostID, 'A');
  assert.equal(f.app.wsId, 'later-A');
  assert.equal(f.nav.calls.switches.length, 1);
  const notices = f.toasts.filter(args => args[2]?.action);
  assert.equal(notices.length, 2);
  await notices[1][2].action.run();
  assert.equal(f.app.wsId, 'workspace-2');
  assert.equal(f.nav.calls.switches.at(-1).id, 'workspace-2');
});

test('restore with a living intent still opens the restored workspace', async () => {
  const f = deletedOwnerFixture(), opened = f.open();
  f.list.resolve([{ name: 'backup-A', restored: false }]);
  assert.equal(await opened, true);
  const row = f.elements.find(el => el.role === 'listitem' && typeof el.onclick === 'function');
  const done = row.onclick();
  f.restore.resolve({ workspace: { id: 'restored-A', name: 'Restored A', projectId: 'project-A' }, warnings: [] });
  await done;
  assert.equal(f.calls.restore[0].hostID, 'A');
  assert.equal(f.app.wsId, 'restored-A');
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['current-A', 'restored-A']);
  assert.equal(f.calls.reveals, 1);
  assert.equal(f.nav.calls.switches.length, 1);
});

test('stale restore keeps source catalog and explicit source-host toast', async () => {
  const f = deletedOwnerFixture(), opened = f.open();
  f.list.resolve([{ name: 'backup-A', restored: false }]);
  assert.equal(await opened, true);
  const row = f.elements.find(el => el.role === 'listitem' && typeof el.onclick === 'function');
  const done = row.onclick();
  await f.nav.sandbox.pick('current-B', null, 'B');
  f.app.workspaces = [{ id: 'current-B', hostID: 'B' }];
  f.restore.resolve({ workspace: { id: 'restored-A', name: 'Restored A', projectId: 'project-A' }, warnings: [] });
  await done;
  assert.equal(f.app.wsId, 'current-B');
  assert.deepEqual(f.app.workspaces.map(w => w.id), ['current-B']);
  const restored = f.catalogs.get('A').workspaces.find(w => w.id === 'restored-A');
  assert.equal(restored.hostID, 'A');
  assert.equal(f.calls.catalogs.length, 1);
  assert.equal(f.calls.catalogs[0].hostID, 'A');
  const notice = f.toasts.find(args => args[0] === '已恢复「Restored A」' && args[2]?.action);
  assert.ok(notice);
  await notice[2].action.run();
  assert.equal(f.nav.activeHostID(), 'A');
  assert.equal(f.app.wsId, 'restored-A');
  assert.equal(f.nav.calls.hosts.at(-1).hostID, 'A');
});
