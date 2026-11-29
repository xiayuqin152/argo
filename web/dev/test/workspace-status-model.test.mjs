import test from 'node:test';
import assert from 'node:assert/strict';
import {
  WORKSPACE_STATUSES, normalizeWorkspaceStatus, workspaceStatusLabel,
  sanitizeWorkspaceBoardFilters, hasWorkspaceBoardFilters,
  filterWorkspaces, workspaceBoardCounts, groupWorkspaceLanes,
  workspaceCompletionHint, WORKSPACE_STATUS_DRAG_TYPE, WORKSPACE_STATUS_DRAG_HOST_TYPE,
  writeWorkspaceDrag, hasWorkspaceDrag, readWorkspaceDrag, readWorkspaceDragHost, workspaceDropPlan,
  laneAddProject, laneAddTitle, newWorkspaceStatusHint,
} from '../../js/workspace-status-model.js';

const rows = [
  { id: 'unset', projectId: 'p1', name: '账单 API', status: '', roots: [{ path: '/repo/api' }] },
  { id: 'todo', projectId: 'p1', name: '账单 Web', status: 'todo', roots: [{ path: '/repo/web' }] },
  { id: 'progress', projectId: 'p2', name: '登录修复', status: 'in-progress', roots: [{ path: '/repo/login' }] },
  { id: 'review', projectId: 'p2', name: '账务待审', status: 'in-review', roots: [] },
  { id: 'done', projectId: 'p2', name: '旧需求', status: 'completed', roots: [] },
  { id: 'future', projectId: 'p2', name: '未来字段', status: 'future-value', roots: [] },
];
const projectName = (id) => ({ p1: '账单项目', p2: '平台项目' })[id] || id;
const ids = (list) => list.map((x) => x.id);

test('manual status vocabulary stays separate and unknown stored values read as unset', () => {
  assert.deepEqual(WORKSPACE_STATUSES.map((x) => x.key), ['', 'todo', 'in-progress', 'in-review', 'completed']);
  for (const { key, label } of WORKSPACE_STATUSES) assert.equal(workspaceStatusLabel(key), label);
  assert.equal(normalizeWorkspaceStatus('working'), '');
  assert.equal(normalizeWorkspaceStatus('done'), '');
  assert.equal(normalizeWorkspaceStatus(undefined), '');
  assert.deepEqual(sanitizeWorkspaceBoardFilters({ projects: ['p1', 2, 'p1'], statuses: ['todo', 'done', '', 'todo'] }), { projects: ['p1'], statuses: ['todo', ''] });
  assert.equal(hasWorkspaceBoardFilters({ projects: [], statuses: [''] }), true);
  assert.equal(hasWorkspaceBoardFilters(null), false);
});

test('lane grouping keeps all five drop lanes and never derives a manual state', () => {
  const lanes = groupWorkspaceLanes(rows);
  assert.deepEqual(lanes.map((x) => x.key), ['', 'todo', 'in-progress', 'in-review', 'completed']);
  assert.deepEqual(lanes.map((x) => ids(x.workspaces)), [['unset', 'future'], ['todo'], ['progress'], ['review'], ['done']]);
  const empty = groupWorkspaceLanes([]);
  assert.equal(empty.length, 5);
  assert.ok(empty.every((lane) => lane.workspaces.length === 0));
  assert.equal(rows[0].status, '', 'grouping did not mutate the workspace');
  assert.equal(rows[5].status, 'future-value', 'normalization is view-only');
});

test('workspace filters combine project, text and explicit manual statuses', () => {
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName })), ids(rows));
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, statuses: [''] })), ['unset', 'future']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, statuses: ['todo'] })), ['todo']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, statuses: ['', 'in-review'] })), ['unset', 'review', 'future']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, projects: ['p1'], statuses: ['todo'] })), ['todo']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, query: '账单 api' })), ['unset']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, query: '平台 登录' })), ['progress']);
  assert.deepEqual(ids(filterWorkspaces(rows, { projectName, query: '/repo/web' })), ['todo']);

  const counts = workspaceBoardCounts(rows, { projectName, projects: ['p1'], statuses: ['todo'] });
  assert.deepEqual(counts.projects, { p1: 1 });
  assert.deepEqual(counts.statuses, { '': 1, todo: 1 });
  assert.deepEqual(workspaceBoardCounts(rows, { projectName, query: '账单' }).statuses, { '': 1, todo: 1 });
});

test('drop plan accepts only an existing card, a known lane and a real transition', () => {
  assert.deepEqual(workspaceDropPlan(rows, 'todo', 'in-review'), { id: 'todo', from: 'todo', status: 'in-review' });
  assert.deepEqual(workspaceDropPlan(rows, 'unset', ''), null, 'same-lane drop is a no-op');
  assert.deepEqual(workspaceDropPlan(rows, 'future', 'completed'), { id: 'future', from: '', status: 'completed' });
  for (const [id, lane] of [['missing', 'todo'], ['todo', 'done'], ['todo', 'working'], [null, 'todo']]) {
    assert.equal(workspaceDropPlan(rows, id, lane), null, `${id} -> ${lane}`);
  }
  assert.equal(rows[1].status, 'todo', 'planning a drop does not write state');
});

test('drag payload is bounded and namespaced; plain text/file drags are rejected', () => {
  const values = new Map(), types = new Set();
  const dt = {
    types,
    setData(type, value) { values.set(type, value); types.add(type); },
    getData(type) { return values.get(type) || ''; },
  };
  assert.equal(writeWorkspaceDrag(dt, 'todo'), true);
  assert.equal(dt.effectAllowed, 'move');
  assert.equal(values.get('text/plain'), 'todo');
  assert.equal(hasWorkspaceDrag(dt), true);
  assert.equal(readWorkspaceDrag(dt), 'todo');
  assert.equal(readWorkspaceDragHost(dt), '', 'a payload without a host is the focused host');
  assert.equal(WORKSPACE_STATUS_DRAG_TYPE, 'application/x-argo-workspace-id');
  assert.equal(hasWorkspaceDrag({ types: ['text/plain'], getData: () => 'todo' }), false);
  assert.equal(readWorkspaceDrag({ types: ['Files'], getData: () => 'todo' }), null);
  assert.equal(readWorkspaceDragHost({ types: ['Files'], getData: () => 'x' }), '');
  assert.equal(writeWorkspaceDrag(dt, 'x'.repeat(257)), false);
});

test('OVF-ALL: the drag names its host, so equal workspace ids are two cards', () => {
  const values = new Map(), types = new Set();
  const dt = {
    types,
    setData(type, value) { values.set(type, value); types.add(type); },
    getData(type) { return values.get(type) || ''; },
  };
  assert.equal(writeWorkspaceDrag(dt, 'ws', '22222222-2222-4222-8222-222222222222'), true);
  assert.equal(readWorkspaceDrag(dt), 'ws');
  assert.equal(readWorkspaceDragHost(dt), '22222222-2222-4222-8222-222222222222');
  assert.equal(WORKSPACE_STATUS_DRAG_HOST_TYPE, 'application/x-argo-workspace-host');
  assert.equal(writeWorkspaceDrag(dt, 'ws', 'bad host!'), false, 'an invalid host id is refused');
  const twoHosts = [
    { id: 'ws', hostID: '11111111-1111-4111-8111-111111111111', status: '' },
    { id: 'ws', hostID: '22222222-2222-4222-8222-222222222222', status: 'todo' },
  ];
  assert.deepEqual(workspaceDropPlan(twoHosts, 'ws', 'in-review', '22222222-2222-4222-8222-222222222222'), { id: 'ws', from: 'todo', status: 'in-review' });
  assert.deepEqual(workspaceDropPlan(twoHosts, 'ws', 'in-review', '11111111-1111-4111-8111-111111111111'), { id: 'ws', from: '', status: 'in-review' });
  assert.equal(workspaceDropPlan(twoHosts, 'ws', 'in-review', '33333333-3333-4333-8333-333333333333'), null, 'a host that does not own the card is a no-op');
  assert.deepEqual(workspaceDropPlan(twoHosts, 'ws', 'in-review'), { id: 'ws', from: '', status: 'in-review' }, 'a host-less payload keeps the single-host behavior');
});

test('Agent/MR completion only creates a hint and never changes manual status', () => {
  const started = new Date(Date.now() - 60_000).toISOString();
  const ws = { id: 'w', status: 'in-review' };
  const done = [{ ws: 'w', state: 'done', stateStartedAt: started }];
  assert.equal(workspaceCompletionHint(ws, done, []), 'Agent 已完成，可标为已完成');
  assert.equal(workspaceCompletionHint(ws, [...done, { ws: 'w', state: 'working' }], []), '');
  assert.equal(workspaceCompletionHint(ws, [{ ws: 'other', state: 'done', stateStartedAt: started }], []), '');
  assert.equal(workspaceCompletionHint(ws, done, [{ at: 1, error: '', mr: { status: 'merged' } }]), 'MR 已合并，可标为已完成');
  assert.equal(workspaceCompletionHint(ws, [], [{ at: 0, error: '', mr: { status: 'merged' } }]), '');
  assert.equal(workspaceCompletionHint(ws, [], [{ at: 1, error: 'stale', mr: { status: 'merged' } }]), '');
  assert.equal(workspaceCompletionHint({ ...ws, status: 'completed' }, done, [{ at: 1, mr: { status: 'merged' } }]), '');
  assert.equal(ws.status, 'in-review');
});

test('lane ＋: the new workspace goes to the one filtered project, else the open workspace\'s; the dialog names the status it starts with', () => {
  assert.equal(laneAddProject({ projects: ['p2'], statuses: [] }, 'p1'), 'p2');
  assert.equal(laneAddProject({ projects: ['p2', 'p3'], statuses: [] }, 'p1'), 'p1', 'two selected projects: no single answer');
  assert.equal(laneAddProject({ projects: [], statuses: ['todo'] }, 'p1'), 'p1');
  assert.equal(laneAddProject(null, 'p1'), 'p1');
  assert.equal(laneAddProject(undefined, undefined), undefined);
  assert.equal(laneAddTitle('待办'), '在「待办」新建工作区');
  assert.equal(newWorkspaceStatusHint('todo'), '创建后人工状态：待办');
  assert.equal(newWorkspaceStatusHint('in-review'), '创建后人工状态：待审');
  assert.equal(newWorkspaceStatusHint(''), '', '无状态 lane: nothing to announce');
  assert.equal(newWorkspaceStatusHint('bogus'), '', 'an unknown value is treated as no status');
  // Every lane has a ＋ title and (but 无状态) a hint, from the one status table.
  for (const { key, label } of WORKSPACE_STATUSES) {
    assert.ok(laneAddTitle(label).includes(label));
    assert.equal(!!newWorkspaceStatusHint(key), key !== '');
  }
});
