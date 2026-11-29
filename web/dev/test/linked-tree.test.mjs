// D65: a repository's linked worktrees come with it, grouped into tasks by
// name; idle tasks fold into 「更早」. Pure tree rules (contexts.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { buildTree, allContexts, switcherContexts, contextDetail, taskKey } from '../../js/contexts.js';

const A = '/r/a/main', B = '/r/b/main';
const wt = (repo, name, idle = '') => ({ path: `${repo.replace('/main', '')}/worktrees/${name}`, name: `${repo.split('/')[2]} · ${name}`, repo, kind: 'worktree', worktree: name, linked: repo, idle });
const ws = (roots, focus) => ({
  id: 'w', roots, focus,
  tasks: [...new Set(roots.filter((r) => r.worktree).map((r) => r.worktree))].map((name) => ({ name, roots: roots.filter((r) => r.worktree === name).map((r) => r.path), retired: false })),
});
const roots = [
  { path: A, name: 'a', repo: A, kind: 'main' }, { path: B, name: 'b', repo: B, kind: 'main' },
  wt(A, 'live'), wt(B, 'live', 'inactive'), // one active child keeps the task
  wt(A, 'old', 'inactive'), wt(B, 'old', 'merged'), // every child idle → 更早
  wt(B, 'only-b'),
];

test('linked worktrees show when the repository they come with is focused', () => {
  const t = buildTree(ws(roots, [A]), { focus: new Set([A]) });
  const names = (list) => list.map((x) => `${x.name}:${x.children.map((c) => c.path.split('/')[2]).join('+')}`);
  assert.deepEqual(names(t.tasks), ['live:a']);
  assert.deepEqual(names(t.earlier), ['old:a']);
  const both = buildTree(ws(roots, [A, B]), { focus: new Set([A, B]) });
  assert.deepEqual(names(both.tasks).sort(), ['live:a+b', 'only-b:b']);
  assert.deepEqual(names(both.earlier), ['old:a+b'], 'grouped across repositories by name');
  const none = buildTree(ws(roots, []), { focus: new Set() });
  assert.equal(none.tasks.length + none.earlier.length, 0, 'nothing focused, nothing shown');
});

test('a task with an Agent, a live terminal or just created stays out of 更早', () => {
  const w = ws(roots, [A, B]);
  const old = taskKey('old');
  const withAgent = buildTree(w, { focus: new Set([A, B]), agents: new Map([[old, [{ state: 'working' }]]]) });
  assert.ok(withAgent.tasks.some((t) => t.name === 'old') && !withAgent.earlier.length);
  const busy = buildTree(w, { focus: new Set([A, B]), busy: new Set(['root:' + wt(A, 'old').path]) });
  assert.ok(busy.tasks.some((t) => t.name === 'old'));
});

test('search, the switcher and Agent lookup still reach 更早', () => {
  const w = ws(roots, [A, B]);
  const t = buildTree(w, { focus: new Set([A, B]) });
  assert.ok(!allContexts(t).some((x) => x.key === taskKey('old')));
  assert.ok(allContexts(t, { earlier: true }).some((x) => x.key === taskKey('old')));
  assert.ok(!switcherContexts(t).some((x) => x.key === taskKey('old')));
  assert.ok(switcherContexts(t, { earlier: true }).some((x) => x.key === taskKey('old')));
  const q = buildTree(w, { focus: new Set([A, B]), q: 'old' });
  const hit = q.tasks.find((x) => x.name === 'old');
  assert.ok(hit?.earlier && q.earlier.length === 0, 'a query lists matching 更早 tasks with the others');
  assert.match(contextDetail(hit), /^更早/);
});
