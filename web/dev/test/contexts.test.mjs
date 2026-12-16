// Context tree (sidebar) and the VS Code iframe LRU. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { needsYou, repoHintFolders, repoHintText, directoryRows, buildTree, visibleOrder, allContexts, searchContexts, contextRoots, launchRoot, contextOf, rootKey, taskKey, parseKey, sortItems, topStatus, agentCwd, agentContext, contextKind, editorRoots, editorOpensByDefault, editorDefaultRoot, contextDetail, editorTabForPath } from '../../js/contexts.js';
import { LRU } from '../../js/lru.js';

const C = '/h/ws/demo';
const ws = {
  id: 'w1', name: 'demo',
  roots: [
    { path: C, name: '工作区文件', repo: '', kind: 'folder', git: null },
    { path: C + '/repos/api/main', name: 'api', repo: 'api', kind: 'main', git: { branch: 'master', dirty: false } },
    { path: C + '/repos/api/worktrees/feat-x', name: 'api · feat-x', repo: 'api', kind: 'worktree', worktree: 'feat-x', git: { branch: 'feat-x', dirty: true } },
    { path: C + '/repos/web/main', name: 'web', repo: 'web', kind: 'main', git: { branch: 'main', dirty: null } },
    { path: C + '/repos/web/worktrees/feat-x', name: 'web · feat-x', repo: 'web', kind: 'worktree', worktree: 'feat-x', git: { branch: 'feat-x', dirty: false } },
    { path: C + '/repos/tools', name: 'tools', repo: 'tools', kind: 'repo', git: { branch: 'dev', dirty: false } },
  ],
  tasks: [{ name: 'feat-x', roots: [C + '/repos/api/worktrees/feat-x', C + '/repos/web/worktrees/feat-x'] }],
};
test('task launches retain the preferred repository until it goes offline', () => {
  const key = taskKey('feat-x'), [first, second] = ws.tasks[0].roots;
  assert.equal(launchRoot(ws, key, second), second);
  const offline = { ...ws, roots: ws.roots.map(r => ({ ...r, missing: r.path === first })) };
  assert.equal(launchRoot(offline, key, first), second);
  assert.equal(launchRoot(offline, rootKey(first), second), first);
  assert.equal(launchRoot(offline, taskKey('gone'), second), undefined);
});

// The server contract always returns an explicit focus array; a full-tree
// fixture passes every root explicitly instead of relying on a fallback.
const allFocus = (w = ws) => new Set((w.roots || []).map((r) => r.path));
// The same without the plain parent folder, for tests of the repository tree.
const repoFocus = (w = ws) => new Set((w.roots || []).filter((r) => r.kind !== 'folder').map((r) => r.path));

test('folder workspace → folder and trunk repos, task with its worktrees', () => {
  const t = buildTree(ws, { focus: repoFocus(ws) });
  assert.deepEqual(t.main.map((x) => x.name), ['api', 'web', 'tools']);
  assert.deepEqual(t.more, []);
  assert.equal(t.tasks.length, 1);
  assert.equal(t.tasks[0].key, taskKey('feat-x'));
  assert.equal(t.tasks[0].branch, 'feat-x');
  assert.equal(t.tasks[0].dirty, true);
  assert.deepEqual(t.tasks[0].children.map((x) => [x.name, x.sub]), [['api', 'feat-x'], ['web', 'feat-x']]);
});
test('agents waiting for you sort first, others keep order; task aggregates children', () => {
  const agents = new Map([
    [rootKey(C + '/repos/tools'), [{ run: 'r1', state: 'waiting', title: 'x' }]],
    [rootKey(C + '/repos/web/worktrees/feat-x'), [{ run: 'r2', state: 'waiting' }, { run: 'r3', state: 'working' }]],
  ]);
  const t = buildTree(ws, { agents, focus: repoFocus(ws) });
  assert.deepEqual(t.main.map((x) => x.name), ['tools', 'api', 'web']);
  assert.ok(t.main[0].need);
  assert.equal(t.tasks[0].need, true);
  assert.deepEqual(t.tasks[0].children.map((x) => x.name), ['web', 'api']);
  assert.equal(topStatus([{ state: 'working' }, { state: 'error' }]), 'error');
  assert.deepEqual(sortItems([{ n: 1, need: false }, { n: 2, need: true }, { n: 3, need: false }]).map((x) => x.n), [2, 1, 3]);
});
test('many repos: selected / busy ones in front, the rest under 更多仓库', () => {
  const many = { ...ws, roots: [ws.roots[0], ...Array.from({ length: 12 }, (_, i) => ({ path: `${C}/repos/r${i}/main`, name: 'r' + i, repo: 'r' + i, kind: 'main' }))], tasks: [] };
  const t = buildTree(many, { selected: new Set([`${C}/repos/r5/main`]), busy: new Set([rootKey(`${C}/repos/r9/main`)]), focus: repoFocus(many) });
  assert.deepEqual(t.main.map((x) => x.name), ['r5', 'r9']);
  assert.equal(t.more.length, 10);
  assert.equal(visibleOrder(t).length, 2);
  assert.equal(visibleOrder(t, { moreOpen: true }).length, 12);
});
test('filter by name / branch; tasks keep matching children', () => {
  let t = buildTree(ws, { q: 'tools', focus: repoFocus(ws) });
  assert.deepEqual(t.main.map((x) => x.name), ['tools']);
  assert.equal(t.tasks.length, 0);
  t = buildTree(ws, { q: 'feat', focus: repoFocus(ws) });
  assert.equal(t.tasks[0].children.length, 2);
  t = buildTree(ws, { q: 'master', focus: repoFocus(ws) });
  assert.deepEqual(t.main.map((x) => x.name), ['api']);
});
test('context roots / reverse lookup', () => {
  assert.deepEqual(contextRoots(ws, taskKey('feat-x')), ws.tasks[0].roots);
  assert.deepEqual(contextRoots(ws, rootKey(C + '/repos/api/main')), [C + '/repos/api/main']);
  assert.deepEqual(contextRoots(ws, rootKey('/etc')), []);
  assert.equal(contextOf(ws, C + '/repos/api/main/cmd/x.go'), rootKey(C + '/repos/api/main'));
  assert.equal(contextOf(ws, C + '/AGENTS.md'), rootKey(C));
  assert.equal(contextOf(ws, '/tmp'), null);
  assert.deepEqual(parseKey('task:a:b'), { type: 'task', name: 'a:b' });
  assert.equal(parseKey('x'), null);
});
test('switcher search: repo name, task name and branch', () => {
  const list = allContexts(buildTree(ws, { focus: allFocus(ws) }));
  assert.equal(list.length, 7);
  assert.equal(searchContexts(list, 'tools')[0].it.name, 'tools');
  assert.equal(searchContexts(list, 'feat')[0].it.key, taskKey('feat-x'));
  assert.equal(searchContexts(list, 'dev')[0].it.name, 'tools');
  assert.equal(searchContexts(list, 'zzz').length, 0);
});
test('retired task keeps exact historical contexts and Agent mapping, only active navigation hides it', () => {
  const retired = { ...ws, tasks: ws.tasks.map(t => ({ ...t, retired: true })) };
  const context = taskKey('feat-x'), root = ws.tasks[0].roots[0];
  assert.deepEqual(contextRoots(retired, context), ws.tasks[0].roots);
  assert.deepEqual(contextRoots(retired, rootKey(root)), [root]);
  assert.equal(agentContext(retired, root + '/src/file.js', context), context);
  assert.deepEqual(editorRoots(retired, context), ws.tasks[0].roots);
  assert.equal(buildTree(retired, { focus: allFocus(retired) }).tasks.length, 0);
  assert.ok(!allContexts(buildTree(retired, { focus: allFocus(retired) })).some(it => it.key === rootKey(root)));
  const history = allContexts(buildTree(retired, { includeRetired: true, focus: allFocus(retired) }));
  assert.equal(history.find(it => it.key === context).retired, true);
  assert.ok(history.some(it => it.key === rootKey(root)));
  assert.equal(searchContexts(history, 'feat-x')[0].it.key, context);
});
test('a retired task row says 已退役 even when its worktrees share a branch', () => {
  const retired = { ...ws, tasks: ws.tasks.map(t => ({ ...t, retired: true })) };
  const key = taskKey('feat-x');
  const row = (w, info) => allContexts(buildTree(w, { ...info, focus: allFocus(w) })).find(it => it.key === key);
  assert.equal(row(ws, {}).branch, 'feat-x');
  assert.equal(contextDetail(row(ws, {})), 'feat-x');
  assert.equal(contextDetail(row(retired, { includeRetired: true })), '已退役 · feat-x');
  assert.equal(contextDetail({ kind: 'task', retired: true, sub: '已退役 · 2 个仓库' }), '已退役');
  assert.equal(contextDetail({ kind: 'folder', path: '/h/notes' }), '/h/notes');
  // FT30-01: a repository mid-rebase says so before its (detached, empty) branch.
  const op = { kind: 'rebase', step: 3, total: 7, conflicts: 2 };
  const tools = allContexts(buildTree(ws, { focus: allFocus(), git: new Map([[C + '/repos/tools', { branch: '', op }]]) })).find((it) => it.path === C + '/repos/tools');
  assert.equal(contextDetail(tools), 'rebase 中 3/7 · 2 个冲突');
});
test('LRU keeps the most recent N and reports evictions', () => {
  const l = new LRU(2);
  assert.deepEqual(l.touch('a'), []);
  assert.deepEqual(l.touch('b'), []);
  assert.deepEqual(l.touch('a'), []);
  assert.deepEqual(l.touch('c'), ['b']);
  assert.deepEqual(l.keys(), ['c', 'a']);
  assert.deepEqual(l.setMax(1), ['a']);
  assert.deepEqual(l.setMax(3), []);
  l.touch('d'); l.touch('e');
  assert.deepEqual(l.keys(), ['e', 'd', 'c']);
  l.delete('d');
  assert.ok(!l.has('d'));
  assert.equal(new LRU(0).max, 1);
});

test('agent cwd follows an existing root, keeps tasks, and respects the boundary', () => {
  const api = rootKey(C + '/repos/api/main');
  const web = rootKey(C + '/repos/web/main');
  const wt = rootKey(C + '/repos/web/worktrees/feat-x');
  const task = taskKey('feat-x');
  // A move from one existing context to another changes the agent's context.
  assert.equal(agentContext(ws, C + '/repos/web/main/src/x.js', api), web);
  // A cwd outside every root keeps the terminal's context.
  assert.equal(agentContext(ws, '/tmp/elsewhere', api), api);
  // Inside a task's roots the task grouping survives.
  assert.equal(agentContext(ws, C + '/repos/api/worktrees/feat-x/cmd/x', task), task);
  assert.equal(agentContext(ws, C + '/repos/web/worktrees/feat-x/src/x', task), task);
  // Moving outside the task's roots goes to the root the cwd belongs to.
  assert.equal(agentContext(ws, C + '/repos/web/main/x', task), web);
  assert.equal(agentContext(ws, null, task), task);
  assert.equal(agentContext(ws, C + '/repos/web/main/x', null), web);
});

test('effective agent cwd uses the reported cwd only inside the workspace', () => {
  const home = C + '/repos/web/main';
  assert.equal(agentCwd(ws, home + '/src/x', C + '/repos/api/main'), home + '/src/x');
  assert.equal(agentCwd(ws, '/tmp/elsewhere', C + '/repos/api/main'), C + '/repos/api/main');
  assert.equal(agentCwd(ws, '', C + '/repos/api/main'), C + '/repos/api/main');
  assert.equal(agentCwd(ws, '/tmp/elsewhere', null), null);
});

test('editor defaults: repos/tasks open, workspace and folder start terminal-only', () => {
  const api = rootKey(C + '/repos/api/main');
  assert.equal(contextKind(ws, api), 'main');
  assert.equal(contextKind(ws, rootKey(C)), 'folder');
  assert.equal(contextKind(ws, taskKey('feat-x')), 'task');
  assert.equal(editorOpensByDefault(ws, api), true);
  assert.equal(editorOpensByDefault(ws, taskKey('feat-x')), true);
  assert.equal(editorOpensByDefault(ws, rootKey(C)), false);
  assert.equal(editorOpensByDefault({ ...ws, roots: [{ path: C, name: 'x', kind: 'folder' }] }, rootKey(C)), false);
  // A repository context offers its own root; a plain folder offers every
  // authorized root so the user can pick a repository; a task keeps its repos.
  assert.deepEqual(editorRoots(ws, api), [C + '/repos/api/main']);
  assert.deepEqual(editorRoots(ws, taskKey('feat-x')), ws.tasks[0].roots);
  assert.deepEqual(editorRoots(ws, rootKey(C)), ws.roots.map((r) => r.path));
  assert.equal(editorDefaultRoot(ws, api, null), C + '/repos/api/main');
  assert.equal(editorDefaultRoot(ws, rootKey(C), C + '/repos/api/main'), null);
  // A task keeps one multi-root window; no single directory is picked.
  assert.equal(editorDefaultRoot(ws, taskKey('feat-x'), C + '/repos/web/worktrees/feat-x'), null);
  // A preferred directory outside the context is not adopted.
  assert.equal(editorDefaultRoot(ws, api, C + '/repos/web/main'), C + '/repos/api/main');
});

test('workspace focus narrows requirement/editor navigation without changing root authorization', () => {
  const focused = { ...ws, focus: [C + '/repos/web/main', C + '/repos/web/worktrees/feat-x'] };
  const t = buildTree(focused, { focus: new Set(focused.focus) });
  assert.deepEqual(t.main.map((x) => x.name), ['web']);
  assert.deepEqual(t.tasks.map((x) => [x.name, x.children.map((c) => c.name)]), [['feat-x', ['web']]]);
  assert.deepEqual(allContexts(t).map((x) => x.key).sort(), [taskKey('feat-x'), rootKey(C + '/repos/web/main'), rootKey(C + '/repos/web/worktrees/feat-x')].sort());
  // Authorization/context identity still covers every Project root.
  assert.deepEqual(contextRoots(focused, rootKey(C + '/repos/api/main')), [C + '/repos/api/main']);
  assert.equal(contextOf(focused, C + '/repos/api/main/x'), rootKey(C + '/repos/api/main'));
  // Explicit empty focus is not the legacy "all roots" state.
  const empty = { ...ws, focus: [] };
  assert.deepEqual(allContexts(buildTree(empty, { focus: new Set() })), []);
  // Omitting focus is an empty selection, never an implicit all-roots tree.
  assert.deepEqual(allContexts(buildTree(ws)), []);
});

test('an external view-only root shows in the tree even without focus selection', () => {
  const extPath = C + '/scan/hand-made';
  const withExternal = {
    ...ws,
    focus: [C + '/repos/web/main'],
    roots: [...ws.roots, { path: extPath, name: 'other-repo · hand-made', repo: C + '/other-repo', kind: 'worktree', worktree: 'hand-made', external: true, git: null }],
  };
  // Web/main is focused; the external root was never picked in 管理关注仓库
  // but still appears because the user showed it on the worktree page.
  const t = buildTree(withExternal, { focus: new Set(withExternal.focus) });
  const keys = allContexts(t).map((x) => x.key);
  assert.ok(keys.includes(rootKey(C + '/repos/web/main')), 'focused root present');
  assert.ok(keys.includes(rootKey(extPath)), 'external root bypasses focus');
  // A non-external, non-focused root stays hidden.
  assert.ok(!keys.includes(rootKey(C + '/repos/api/main')), 'unfocused ordinary root hidden');
  // With an empty focus, ordinary roots vanish but the external one survives.
  const emptyFocus = { ...withExternal, focus: [] };
  const emptyTree = buildTree(emptyFocus, { focus: new Set() });
  const emptyKeys = allContexts(emptyTree).map((x) => x.key);
  assert.deepEqual(emptyKeys, [rootKey(extPath)]);
});

test('WF-11 a terminal file link keeps the multi-root editor that already has its repository', () => {
  const api = C + '/repos/api/worktrees/feat-x', web = C + '/repos/web/worktrees/feat-x', file = api + '/pkg/a.go';
  const task = { id: 't-task', context: taskKey('feat-x'), roots: [api, web] };
  const single = { id: 't-api', context: rootKey(api), roots: [api] };
  const folder = { id: 't-ws', context: rootKey(C), roots: [C] };
  // The task terminal's link opens in the task tab, not a new single-repo tab.
  assert.deepEqual(editorTabForPath(ws, [task], 't-task', taskKey('feat-x'), file), { context: taskKey('feat-x'), roots: [api, web] });
  // A task with no editor tab yet opens its multi-root editor.
  assert.deepEqual(editorTabForPath(ws, [], null, taskKey('feat-x'), file), { context: taskKey('feat-x'), roots: [api, web] });
  // A worktree context's link reuses the open task tab (it has that repo) over a new single-root tab.
  assert.deepEqual(editorTabForPath(ws, [folder, task], 't-ws', rootKey(api), file).context, taskKey('feat-x'));
  // The active tab wins, then the link's own context, then the widest.
  assert.equal(editorTabForPath(ws, [task, single], 't-api', taskKey('feat-x'), file).context, rootKey(api));
  assert.equal(editorTabForPath(ws, [task, single], 't-ws', rootKey(api), file).context, rootKey(api));
  const narrowTask = { id: 't-narrow', context: taskKey('feat-x'), roots: [api] };
  assert.deepEqual(editorTabForPath(ws, [narrowTask, task], null, taskKey('feat-x'), file).roots, [api, web]);
  // A parent folder tab does not take a repository's link; nothing open -> the repo's own tab.
  assert.deepEqual(editorTabForPath(ws, [folder], 't-ws', rootKey(api), file), { context: rootKey(api), roots: [api] });
  assert.deepEqual(editorTabForPath(ws, [folder], 't-ws', rootKey(C), C + '/notes.md'), { context: rootKey(C), roots: [C] });
  // A tab with a folder no longer in the workspace is skipped; outside every root -> null.
  const stale = { id: 't-stale', context: taskKey('gone'), roots: [api, '/elsewhere'] };
  assert.deepEqual(editorTabForPath(ws, [stale], 't-stale', rootKey(api), file), { context: rootKey(api), roots: [api] });
  assert.equal(editorTabForPath(ws, [task], 't-task', taskKey('feat-x'), '/elsewhere/x.go'), null);
  // A task link to a repo outside the task stays on that repo's own tab.
  const tools = C + '/repos/tools';
  assert.deepEqual(editorTabForPath(ws, [], null, taskKey('feat-x'), tools + '/x.sh'), { context: rootKey(tools), roots: [tools] });
});

test('FT79-01: a context needs the user for a question or a turn that ended with one', () => {
  assert.equal(needsYou([{ state: 'waiting' }]), true);
  assert.equal(needsYou([{ state: 'done', unread: true, endsAsking: '继续吗？' }]), true);
  assert.equal(needsYou([{ state: 'done', unread: false, endsAsking: '继续吗？' }, { state: 'error' }]), false);
});

// W-05: one task can hold two worktrees of the same repository (same name in
// two parent directories). Their rows must be told apart by the parent.
test('same-repo children of one task are labelled by their parent directory', () => {
  const R = '/r/loom/main';
  const roots = [
    { path: R, name: 'loom', repo: R, kind: 'main' },
    { path: '/tmp/argo-delivery-a/wt-amd64', name: 'loom · wt-amd64', repo: R, kind: 'worktree', worktree: 'wt-amd64', linked: R },
    { path: '/tmp/argo-delivery-b/wt-amd64', name: 'loom · wt-amd64', repo: R, kind: 'worktree', worktree: 'wt-amd64', linked: R },
    { path: '/r/other/worktrees/wt-amd64', name: 'other · wt-amd64', repo: '/r/other/main', kind: 'worktree', worktree: 'wt-amd64', linked: R },
  ];
  const ws = { id: 'w', roots, focus: [R], tasks: [{ name: 'wt-amd64', roots: roots.slice(1).map((r) => r.path) }] };
  const [task] = buildTree(ws, { focus: new Set([R]) }).tasks;
  assert.deepEqual(task.children.map((c) => c.name).sort(), ['loom · argo-delivery-a', 'loom · argo-delivery-b', 'other']);
});

// W-04: tasks come in order of their worktrees' last activity (loomd's
// reflog time); a task that needs the user still comes first.
test('tasks are ordered by recent activity', () => {
  const R = '/r/a/main';
  const wt = (name, activity) => ({ path: `/r/a/worktrees/${name}`, name: `a · ${name}`, repo: R, kind: 'worktree', worktree: name, linked: R, activity });
  const roots = [{ path: R, name: 'a', repo: R, kind: 'main' }, wt('alpha', 100), wt('beta', 300), wt('gamma', 200)];
  const ws = { id: 'w', roots, focus: [R], tasks: ['alpha', 'beta', 'gamma'].map((n) => ({ name: n, roots: [`/r/a/worktrees/${n}`] })) };
  assert.deepEqual(buildTree(ws, { focus: new Set([R]) }).tasks.map((t) => t.name), ['beta', 'gamma', 'alpha']);
  const waiting = buildTree(ws, { focus: new Set([R]), agents: new Map([[taskKey('alpha'), [{ state: 'waiting' }]]]) });
  assert.equal(waiting.tasks[0].name, 'alpha');
});

// W-02: the 关注仓库 / 项目目录 panels at hundreds of directories: every term
// must match name or path; repositories come first with their saved
// worktrees right after them, plain folders last.
test('directory panels filter and group saved roots', () => {
  const roots = [
    { path: '/h/notes', name: 'notes', kind: 'folder' },
    { path: '/r/web/worktrees/fix-a', name: 'web · fix-a', repo: '/r/web/main', kind: 'worktree' },
    { path: '/r/api/main', name: 'api', repo: '/r/api/main', kind: 'main' },
    { path: '/r/web/main', name: 'web', repo: '/r/web/main', kind: 'main' },
    { path: '/r/api/worktrees/fix-b', name: 'api · fix-b', repo: '/r/api/main', kind: 'worktree' },
  ];
  assert.deepEqual(directoryRows(roots, '').map((r) => r.name), ['api', 'api · fix-b', 'web', 'web · fix-a', 'notes']);
  assert.deepEqual(directoryRows(roots, 'FIX web').map((r) => r.name), ['web · fix-a']);
  assert.deepEqual(directoryRows(roots, '/h/').map((r) => r.name), ['notes']);
  // A directory that no longer exists goes last, whatever its kind.
  const gone = [{ ...roots[2], missing: true }, ...roots.filter((_, i) => i !== 2)];
  assert.equal(directoryRows(gone, '').at(-1).name, 'api');
});

// FT106-02: only a project made of plain folders is offered its repositories;
// one that already has a repository is not.
test('repository hint applies to folder-only projects', () => {
  assert.deepEqual(repoHintFolders({ roots: [{ path: '/w', kind: 'folder' }, { path: '/n', kind: 'folder' }] }), ['/w', '/n']);
  assert.deepEqual(repoHintFolders({ roots: [{ path: '/w', kind: 'folder' }, { path: '/w/repos/a/main', kind: 'main' }] }), []);
  assert.deepEqual(repoHintFolders({ roots: [] }), []);
  assert.equal(repoHintText(25), '这个目录里有 25 个仓库，加入后任务和工作树才会出现');
});

test('a view-only external context is labelled 外部 in its detail line', () => {
  assert.equal(contextDetail({ external: true, branch: 'feat/x', sub: '', path: '/s/wt' }), '外部 · feat/x');
  assert.equal(contextDetail({ external: true, sub: 'hand-made', path: '/s/wt' }), '外部 · hand-made');
  // Ordinary contexts keep their detail line untouched.
  assert.equal(contextDetail({ branch: 'feat/x', path: '/r/wt' }), 'feat/x');
  // The external flag on a built tree reaches the item shown in the switcher.
  const extPath = C + '/scan/ext-wt';
  const w = { ...ws, focus: [], roots: [...ws.roots, { path: extPath, name: 'ext', repo: C + '/ext', kind: 'worktree', worktree: 'ext-wt', external: true, git: null }] };
  const item = allContexts(buildTree(w, { focus: new Set() })).find((x) => x.key === rootKey(extPath));
  assert.ok(item, 'external item exists');
  assert.equal(item.external, true);
  assert.match(contextDetail(item), /^外部/);
});

test('buildTree search merges matching tasks and earlier tasks without dropping child-only matches', () => {
  const roots = [
    { path: C + '/repos/api/worktrees/old-task', name: 'api · old-task', repo: 'api', kind: 'worktree', worktree: 'old-task', idle: '14d', git: { branch: 'old-branch', dirty: false } },
    { path: C + '/repos/web/worktrees/old-task', name: 'web · old-task', repo: 'web', kind: 'worktree', worktree: 'old-task', idle: '14d', git: { branch: 'special-ui', dirty: false } },
  ];
  const w = { id: 'w2', roots, tasks: [{ name: 'old-task', roots: roots.map((r) => r.path) }] };
  const plain = buildTree(w, { focus: allFocus(w) });
  assert.equal(plain.tasks.length, 0);
  assert.equal(plain.earlier.length, 1);
  // Query matching only one child of an earlier task brings it into tasks with only that child.
  const childMatch = buildTree(w, { q: 'special-ui', focus: allFocus(w) });
  assert.equal(childMatch.earlier.length, 0);
  assert.equal(childMatch.tasks.length, 1);
  assert.deepEqual(childMatch.tasks[0].children.map((c) => c.name), ['web']);
  // Query matching the earlier task name itself keeps all its children.
  const taskMatch = buildTree(w, { q: 'old-task', focus: allFocus(w) });
  assert.equal(taskMatch.tasks.length, 1);
  assert.equal(taskMatch.tasks[0].children.length, 2);
  // contextRoots handles 0, 1, and multiple roots consistently.
  const multi = {
    roots: [{ path: '/r1' }, { path: '/r2' }],
    tasks: [
      { name: 'zero', roots: [] },
      { name: 'one', roots: ['/r1'] },
      { name: 'one-missing', roots: ['/gone'] },
      { name: 'two', roots: ['/r1', '/gone', '/r2'] },
    ],
  };
  assert.deepEqual(contextRoots(multi, taskKey('zero')), []);
  assert.deepEqual(contextRoots(multi, taskKey('one')), ['/r1']);
  assert.deepEqual(contextRoots(multi, taskKey('one-missing')), []);
  assert.deepEqual(contextRoots(multi, taskKey('two')), ['/r1', '/r2']);
});
