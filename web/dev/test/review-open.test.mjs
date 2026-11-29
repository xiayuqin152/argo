// Real page review/editor/bridge modules with inert DOM and transport adapters.
// No server, VS Code installation, CLI, account or user configuration is used.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';
import * as navigation from '../../js/navigation.js';
import * as contexts from '../../js/contexts.js';
import * as unload from '../../js/editor-unload-model.js';
import * as format from '../../js/review-format.js';
import * as mrFormat from '../../js/ext/format.js';
import reviewClient from '../../../vscode-ext/loom-bridge/review-client.js';

const noop = () => {};
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

class Element {
  constructor(tag, props = {}, children = []) {
    this.tag = tag; this.children = []; this.attrs = {}; this.style = {}; this.listeners = new Map();
    Object.assign(this, props);
    this.classList = { toggle: noop, add: noop };
    this.append(...children);
  }
  append(...children) { for (const c of children.flat(Infinity)) if (c instanceof Element) { c.parentElement = this; this.children.push(c); } }
  prepend(child) { child.parentElement = this; this.children.unshift(child); }
  replaceChildren(...children) { this.children = []; this.append(...children); }
  remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter(c => c !== this); }
  replaceWith(child) { this.parentElement?.append(child); this.remove(); }
  querySelector(selector) {
    return this.children.flatMap(child => [child, ...child.descendants()]).find(child =>
      selector.startsWith('.') ? child.tag.split('.').includes(selector.slice(1)) : selector === '[aria-selected="true"]' && child['aria-selected'] === 'true') || null;
  }
  descendants() { return this.children.flatMap(child => [child, ...child.descendants()]); }
  addEventListener(type, fn) { this.listeners.set(type, fn); }
  setAttribute(key, value) { this.attrs[key] = value; }
  removeAttribute(key) { delete this.attrs[key]; }
  scrollIntoView() {}
  focus() {}
}

const h = (tag, props, ...children) => {
  if (!props || typeof props !== 'object' || props instanceof Element || Array.isArray(props)) return new Element(tag, {}, [props, ...children]);
  return new Element(tag, props, children);
};

function loadModule(filename, exports, deps) {
  const original = fs.readFileSync(new URL('../../js/' + filename, import.meta.url), 'utf8');
  const names = new Set();
  for (const line of original.match(/^import .*$/gm) || []) {
    for (const part of line.match(/\{([^}]+)\}/)?.[1].split(',') || []) names.add(part.trim().split(/\s+as\s+/).at(-1));
    const namespace = line.match(/\* as (\w+)/);
    if (namespace) names.add(namespace[1]);
  }
  const imports = Object.fromEntries([...names].map(name => [name, name in deps ? deps[name] : noop]));
  const code = original.replace(/^import .*$/gm, '').replace(/^export /gm, '')
    .replace("import('./file-explorer.js')", 'loadExplorer()');
  return vm.runInNewContext(`(function({${[...names].join(',')}}) { ${code}\nreturn {${exports.join(',')}}; })(imports)`, {
    imports, document: { querySelector: () => null, querySelectorAll: () => [], head: h('head'), addEventListener: noop },
    window: { addEventListener: noop }, ResizeObserver: class { observe() {} disconnect() {} },
    AbortController, AbortSignal, performance, URL, console,
    setTimeout: noop, clearTimeout: noop,
    loadExplorer: async () => ({ setRightPanel: mode => { deps.app.settings.rightPanel = mode; } }),
  }, { filename: 'web/js/' + filename });
}

function fixture({ workspace } = {}) {
  const repo = workspace?.roots[0].path || '/repos/demo #50% +?/服务', ctx = 'root:' + repo;
  const roots = workspace?.roots || [{ path: repo, git: { branch: 'feature' } }];
  const wsID = workspace?.id || 'source';
  const workspaces = [{ ...workspace, id: wsID, roots }, { id: 'other', roots }];
  const ui = () => ({ ctx, codeHidden: false, editorTabs: { tabs: [], active: null } });
  const app = { wsId: wsID, workspaces, ui: ui(), settings: { rightPanel: 'files' } };
  Object.defineProperty(app, 'ws', { get: () => workspaces.find(w => w.id === app.wsId) });
  let host = 'local', nextID = 0, feed;
  const listeners = new Map(), reads = [], sent = [], warnings = [], modals = [], storeData = new Map();
  const bus = {
    on: (name, fn) => { const list = listeners.get(name) || []; list.push(fn); listeners.set(name, list); return noop; },
    emit: (name, ...args) => { for (const fn of listeners.get(name) || []) fn(...args); },
  };
  const focusRef = () => ({ hostID: host, wsID: app.wsId });
  const stillFocused = ref => ref.hostID === host && ref.wsID === app.wsId;
  const responses = [], stats = [], statReads = [], permissions = { editor: true };
  const deps = {
    ...contexts, ...unload, ...navigation, app, h, bus, put: (el, ...children) => el.replaceChildren(...children),
    store: { get: (key, fallback) => storeData.get(key) ?? fallback, set: (key, value) => storeData.set(key, value) },
    activeHostID: () => host, pageHostID: () => 'local', pageOrigin: () => 'http://fixture.test',
    activeClient: () => ({}), clientFor: () => ({ leaf: true }),
    focusRef, stillFocused, hasCap: () => permissions.editor, CAP: { editor: 'editor' }, boot: { vscode: true },
    ensureEditorTabs: () => app.ui.editorTabs, newEditorTabID: () => 'frame-' + ++nextID,
    apiFor: hostID => ({ vscodeUrl: async (ws, context, folders, frame) => {
      reads.push({ hostID, ws, context, folders, frame });
      if (responses.length) return await responses.shift()();
      return { url: '/vscode/?workspace=' + encodeURIComponent('/private/' + frame + '.code-workspace'), scope: '/private/' + frame, folders, ready: true };
    }, stat: async (ws, path) => {
      statReads.push({ hostID, ws, path });
      return stats.length ? await stats.shift()() : { dir: true };
    } }),
    asset: path => path, icon: () => h('svg'), basename: path => path.split('/').at(-1),
    EditorSessions: class {}, editorBootGate: { wait: async () => {} },
    ensureEditorKey: async () => true, keyPath: path => path,
    toast: message => warnings.push(message), toastError: (prefix, error) => warnings.push(prefix + error.message),
    registerRelease: noop, deferRender: () => false,
    subscribeFeed: (_name, _ws, _args, callbacks) => { feed = callbacks; },
    unsubscribeFeed: noop, feedIsOpen: () => true, sendFeed: (_name, message) => { sent.push(message); return true; },
    drawerExtras: [], drawerSections: [], endedExtras: [], paneChips: [], progressExtras: [],
    F: format, state: { on: false },
    ext: { checks: async () => ({ identity: 'fixture', checks: [] }), reviewers: async () => ({ identity: 'fixture', reviewers: [] }) },
    modal: options => {
      const answer = deferred(), ctl = { box: h('div'), close: answer.resolve };
      modals.push({ options, ctl, ...answer }); options.init?.(ctl);
      return answer.promise;
    },
    debounce: fn => fn,
  };
  const bridge = loadModule('vsbridge.js', ['connectBridge', 'sendToCode', 'onBridge', 'onWindowsChange', 'expectWindow', 'expectWindowPending', 'clearExpectedWindow', 'expectedWindowID', 'connectionForScope', 'pendingFor'], deps);
  Object.assign(deps, bridge);
  const code = loadModule('vscode.js', ['initCode', 'prepareReview', 'prepareOpen', 'show', 'source', 'editorTab', 'dropOtherWorkspaces'], deps);
  Object.assign(deps, code);
  code.initCode(h('section'));
  const review = loadModule('review.js', ['openReview', 'repoOf'], deps);
  Object.assign(deps, review);
  const mr = loadModule('ext/mr.js', ['openMrDialog', 'mrDetail'], { ...deps, F: mrFormat });
  const connect = () => bridge.connectBridge(app.wsId, { needWindow: () => { void code.show(); } });
  connect();
  bus.on('want-context', target => { app.ui.ctx = target; });
  format.setMrParser(mrFormat.parseMr);
  return {
    app, ctx, repo, code, bridge, review, mr, reads, sent, warnings, modals, responses, stats, statReads, permissions,
    open: () => review.openReview(ctx, { mode: 'mr', mr: 'demo/svc-api!11', repo }),
    hello: () => {
      const source = code.source();
      assert.ok(source?.scope, 'extension hello needs the workbench server-issued scope');
      feed.onData({ type: 'windows', windows: [{ context: source.context, window: 'native-window', workspaceFile: source.scope, folders: source.folders, seq: 1 }] });
    },
    switchWorkspace: () => { app.wsId = 'other'; app.ui = ui(); connect(); code.dropOtherWorkspaces(); },
    switchHost: () => { host = 'remote'; app.ui = ui(); connect(); code.dropOtherWorkspaces(); },
  };
}

test('member button delivers a canonical worktree review through its registered workspace editor', async () => {
  if (!vm.SourceTextModule) {
    await runNodeTests(['--jitless', '--experimental-vm-modules', '--test', '--test-concurrency=1',
      '--test-name-pattern=member button delivers a canonical worktree review', fileURLToPath(import.meta.url)], {
      timeout: 15000,
      expectedNames: ['member button delivers a canonical worktree review through its registered workspace editor'],
    });
    return;
  }
  const sample = process.env.ARGO_MEMBER_REVIEW_ROOT_FIXTURE
    ? JSON.parse(fs.readFileSync(process.env.ARGO_MEMBER_REVIEW_ROOT_FIXTURE, 'utf8'))
    : { workspace: { id: 'canonical-workspace', roots: [{ path: '/home/dev/workspace', kind: 'folder', git: null }] },
      worktree: { repo: '/canonical/home/dev/workspace/main', path: '/canonical/home/dev/workspace/worktrees/member', base_commit: 'a'.repeat(40) }, stat: { dir: true } };
  const f = fixture({ workspace: sample.workspace });
  f.stats.push(async () => sample.stat);
  const { teamFixture, sampleMembers, settle } = await import('../team-workspace-fixture.mjs');
  const member = sampleMembers(1, 0)[0];
  member.task.worktree = { repo: sample.worktree.repo, path: sample.worktree.path, baseCommit: sample.worktree.base_commit };
  const team = await teamFixture({ members: [member], editor: true, reviewOpen: f.review.openReview });
  team.state.hostID = 'local'; team.state.stat = async () => sample.stat;
  team.app.wsId = f.app.wsId; team.app.ws = f.app.ws; team.app.ui.ctx = f.ctx;
  team.card.ws = f.app.wsId; team.app.agentsByWs.set(f.app.wsId, [team.card]);
  const pane = team.createPane(); await settle(); await settle();
  const button = pane.body.querySelectorAll('button').find(el => el.textContent === '查看登记工作树改动');
  await team.dispatch(button, 'click');
  assert.equal(f.reads.length, 1, JSON.stringify(f.warnings));
  assert.deepEqual(JSON.parse(JSON.stringify(f.reads[0])), { hostID: 'local', ws: sample.workspace.id, context: f.ctx,
    folders: sample.workspace.roots.map(r => r.path), frame: f.reads[0].frame });
  assert.deepEqual(f.statReads, [{ hostID: 'local', ws: sample.workspace.id, path: sample.worktree.path }]);
  assert.equal(f.sent.length, 0, 'review waits for the exact extension window');
  f.hello();
  assert.equal(f.sent.length, 1); assert.equal(f.sent[0].repo, sample.worktree.path);
  assert.equal(f.sent[0].mode, 'branch'); assert.equal(f.sent[0].base, sample.worktree.base_commit);
  assert.equal(f.sent[0].context, f.ctx); assert.equal(f.sent[0].window, 'native-window');
  assert.equal(JSON.stringify(f.sent[0].folders), JSON.stringify(sample.workspace.roots.map(r => r.path)));
  assert.equal(f.app.ws.roots.length, sample.workspace.roots.length, 'no worktree is added to workspace roots');
  console.log(JSON.stringify({ workspace: sample.workspace.id, editorReads: f.reads.length, sent: f.sent.length,
    editorFolders: f.reads[0].folders, reviewRepo: f.sent[0].repo, mode: f.sent[0].mode }));
  pane.dispose();
});

test('unregistered review repos require workspace stat authorization before any editor opens', async () => {
  for (const response of [Object.assign(new Error('forbidden'), { status: 403 }), Object.assign(new Error('not found'), { status: 404 }), null, { dir: false }]) {
    const f = fixture();
    f.stats.push(async () => { if (response instanceof Error) throw response; return response; });
    assert.equal(await f.review.openReview(f.ctx, { mode: 'branch', repo: '/outside/worktree', base: 'main' }), false);
    assert.equal(f.reads.length, 0); assert.equal(f.sent.length, 0);
    assert.equal(f.statReads[0].hostID, 'local'); assert.equal(f.statReads[0].ws, 'source');
  }
});

for (const phase of ['stat', 'editor']) test(`a worktree review cannot survive navigation A → B → A during ${phase}`, async () => {
  const f = fixture(), pending = deferred(), started = deferred();
  const originalUI = f.app.ui, originalWS = f.app.wsId;
  (phase === 'stat' ? f.stats : f.responses).push(() => { started.resolve(); return pending.promise; });
  const opening = f.review.openReview(f.ctx, { mode: 'branch', repo: f.repo + '/worktrees/member', base: 'main' });
  await started.promise;
  f.switchWorkspace(); navigation.beginNavigation();
  f.app.wsId = originalWS; f.app.ui = originalUI; navigation.beginNavigation();
  pending.resolve(phase === 'stat' ? { dir: true } : { url: '/vscode/?workspace=old', scope: '/private/old', folders: [f.repo], ready: true });
  assert.equal(await opening, false); assert.equal(f.sent.length, 0);
  if (phase === 'stat') assert.equal(f.reads.length, 0);
});

test('losing editor permission during canonical stat cannot open a review', async () => {
  const f = fixture(), pending = deferred(), started = deferred();
  f.stats.push(() => { started.resolve(); return pending.promise; });
  const opening = f.review.openReview(f.ctx, { mode: 'branch', repo: f.repo + '/worktrees/member', base: 'main' });
  await started.promise; f.permissions.editor = false; pending.resolve({ dir: true });
  assert.equal(await opening, false); assert.equal(f.reads.length, 0); assert.equal(f.sent.length, 0);
});

test('the same MR action retries a failed editor and waits for its exact extension window', async () => {
  const f = fixture();
  f.responses.push(() => Promise.reject(new Error('fixture editor unavailable')));
  assert.equal(await f.open(), false);
  assert.equal(f.reads.length, 1);
  assert.equal(f.sent.length, 0);
  assert.ok(f.warnings.some(message => message.includes('fixture editor unavailable')));
  assert.equal(await f.open(), true, 'the original review action must create a new editor attempt');
  assert.equal(f.reads.length, 2);
  assert.equal(f.sent.length, 0, 'review waits for extension hello');
  f.hello();
  assert.equal(f.sent.length, 1);
  assert.equal(f.sent[0].repo, f.repo);
  assert.equal(f.sent[0].window, 'native-window');
  assert.equal(JSON.stringify(f.sent[0].folders), JSON.stringify([f.repo]));
});

test('an editor timeout is retryable from the same MR input action', async () => {
  const f = fixture();
  f.responses.push(() => Promise.reject(new DOMException('fixture editor timeout', 'TimeoutError')));
  let opening = f.mr.openMrDialog(f.ctx);
  f.modals.at(-1).resolve('demo/svc-api!11');
  assert.equal(await opening, false);
  opening = f.mr.openMrDialog(f.ctx);
  f.modals.at(-1).resolve('demo/svc-api!11');
  assert.equal(await opening, true);
  f.hello();
  assert.equal(f.reads.length, 2);
  assert.equal(f.sent.length, 1);
});

test('cancelling the MR input opens no editor', async () => {
  const f = fixture(), opening = f.mr.openMrDialog(f.ctx);
  f.modals[0].resolve(null);
  assert.equal(await opening, false);
  assert.equal(f.reads.length, 0);
  assert.equal(f.sent.length, 0);
});

test('a healthy MR detail action selects the right editor and reuses its loaded frame', async () => {
  const f = fixture();
  for (let i = 0; i < 2; i++) {
    const detail = f.mr.mrDetail({ repo: 'demo/svc-api', number: 11, url: 'https://code.example.com/demo/svc-api/merge_requests/11', title: 'Fixture MR', status: 'open' });
    const modal = f.modals.at(-1);
    const button = modal.options.body.descendants().find(el => el.title?.includes('（MR 模式）'));
    assert.ok(button);
    await button.onclick();
    await detail;
    if (i === 0) f.hello();
    assert.equal(f.app.settings.rightPanel, 'editor');
    assert.equal(f.sent.length, i + 1);
  }
  assert.equal(f.reads.length, 1, 'a live workbench must not be reloaded by an explicit open');
});

for (const scope of ['workspace', 'host']) {
  test(`a pending editor URL cannot deliver review after switching ${scope}`, async () => {
    const f = fixture(), pending = deferred(), started = deferred();
    f.responses.push(() => { started.resolve(); return pending.promise; });
    const opening = f.open();
    await started.promise;
    if (scope === 'workspace') f.switchWorkspace(); else f.switchHost();
    pending.resolve({ url: '/vscode/?workspace=old', scope: '/private/old', folders: [f.repo], ready: true });
    assert.equal(await opening, false);
    assert.equal(f.sent.length, 0);
  });
}

test('extension review requests round-trip reserved path characters through the HTTP contract', async () => {
  const requests = [], repo = '/repo/服务 #50% +?', file = 'src/a #50% +?.go';
  const client = reviewClient.createClient(async (method, path, body) => { requests.push({ method, path, body }); return {}; });
  await client.files(repo, { kind: 'refs', base: 'feature/a+b', head: 'HEAD' });
  const query = new URL(requests[0].path, 'http://fixture.test').searchParams;
  assert.equal(query.get('repo'), repo);
  assert.equal(query.get('base'), 'feature/a+b');
  assert.equal(query.get('kind'), 'refs');
  await client.openMR('demo/svc-api!11', repo, false);
  assert.equal(requests[1].body.repo, repo);
  await client.setViewed(repo, 'HEAD', file, true);
  assert.equal(requests[2].body.path, file);
});

test('an MR detail action opened in another workspace cannot select the new workspace editor', async () => {
  const f = fixture();
  const detail = f.mr.mrDetail({ repo: 'demo/svc-api', number: 11, url: 'https://code.example.com/demo/svc-api/merge_requests/11', title: 'Fixture MR', status: 'open' });
  const button = f.modals[0].options.body.descendants().find(el => el.title?.includes('（MR 模式）'));
  assert.ok(button);
  f.switchWorkspace();
  await button.onclick();
  assert.equal(f.reads.length, 0);
  assert.equal(f.sent.length, 0);
  f.modals[0].resolve(null);
  await detail;
});

test('a queued review is cancelled on workspace switch before extension readiness', async () => {
  const f = fixture();
  assert.equal(await f.open(), true);
  assert.equal(f.bridge.pendingFor(f.ctx), 1);
  f.switchWorkspace();
  assert.equal(f.bridge.pendingFor(f.ctx), 0);
  assert.equal(f.sent.length, 0);
  assert.ok(f.warnings.some(message => message.includes('审阅没有送达')));
});

test('ordinary file opens still use their source editor after a failed review', async () => {
  const f = fixture();
  f.responses.push(() => Promise.reject(new Error('fixture editor unavailable')));
  assert.equal(await f.open(), false);
  await f.code.prepareOpen(f.ctx, f.repo + '/src/a #50% +?.go');
  await f.code.show();
  f.hello();
  assert.equal(f.bridge.sendToCode({ type: 'open', context: f.ctx, path: f.repo + '/src/a #50% +?.go', line: 7 }), true);
  assert.equal(f.sent.at(-1).path, f.repo + '/src/a #50% +?.go');
  assert.equal(f.sent.at(-1).window, 'native-window');
  assert.equal(f.sent.at(-1).line, 7);
});

for (const scope of ['workspace', 'host']) {
  test(`an MR input created before a ${scope} switch cannot open in the destination`, async () => {
    const f = fixture(), opening = f.mr.openMrDialog(f.ctx);
    assert.equal(f.modals.length, 1);
    if (scope === 'workspace') f.switchWorkspace(); else f.switchHost();
    f.modals[0].resolve('demo/svc-api!11');
    assert.equal(await opening, false);
    assert.equal(f.reads.length, 0, 'the destination must not prepare an editor for an old dialog');
    assert.equal(f.sent.length, 0);
    const retry = f.mr.openMrDialog(f.ctx);
    f.modals.at(-1).resolve('demo/svc-api!11');
    assert.equal(await retry, true, 'a freshly opened MR input works in the destination');
    assert.equal(f.reads.length, 1);
    assert.equal(f.reads[0].ws, f.app.wsId);
  });
}
