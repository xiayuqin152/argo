// ⌘K switcher (W-09): single-repo tasks are one row, ranking mixes fuzzy
// score, recent use and the current workspace. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { buildTree, allContexts, switcherContexts, searchContexts, rankSwitcher, switcherKey, rootKey, taskKey } from '../../js/contexts.js';

const C = '/h/ws';
function workspace(id, names, extra = []) {
  const roots = [{ path: C + '/repos/loom/main', name: 'loom', repo: 'loom', kind: 'main', git: { branch: 'master' } }];
  const tasks = [];
  for (const n of names) {
    const p = `${C}/repos/loom/worktrees/${n}`;
    roots.push({ path: p, name: `loom · ${n}`, repo: 'loom', kind: 'worktree', worktree: n, git: { branch: n.replace(/-/, '/') } });
    tasks.push({ name: n, roots: [p] });
  }
  for (const t of extra) {
    for (const p of t.roots) roots.push({ path: p, name: p.split('/').slice(-3, -2)[0] + ' · ' + t.name, repo: p.split('/').slice(-3, -2)[0], kind: 'worktree', worktree: t.name, git: { branch: t.name } });
    tasks.push(t);
  }
  return { id, name: id, roots, tasks, focus: roots.map((r) => r.path) };
}
const tree = (w) => buildTree(w, { focus: new Set(w.focus) });

test('a single-repo task is one switcher row carrying both keys; a multi-repo task keeps its rows', () => {
  const multi = { name: 'feat-x', roots: [`${C}/repos/api/worktrees/feat-x`, `${C}/repos/web/worktrees/feat-x`] };
  const w = workspace('w1', ['fix-a'], [multi]);
  const t = tree(w);
  assert.equal(allContexts(t).length, 1 + 2 + 3); // old: task row + worktree row for fix-a
  const rows = switcherContexts(t);
  assert.deepEqual(rows.map((r) => r.key), [rootKey(`${C}/repos/loom/main`), taskKey('fix-a'), taskKey('feat-x'), rootKey(multi.roots[0]), rootKey(multi.roots[1])]);
  const single = rows.find((r) => r.key === taskKey('fix-a'));
  assert.deepEqual(single.keys, [taskKey('fix-a'), rootKey(`${C}/repos/loom/worktrees/fix-a`)]);
  assert.equal(single.sub, 'loom');
  assert.equal(single.branch, 'fix/a');
  // Still found by repository and by branch.
  assert.equal(searchContexts(rows, 'fix/a')[0].it.key, taskKey('fix-a'));
  assert.ok(searchContexts(rows, 'loom').some((r) => r.it.key === taskKey('fix-a')));
  // Opens the one of the two contexts used last, else the task.
  assert.equal(switcherKey(single, 'w1', []), taskKey('fix-a'));
  assert.equal(switcherKey(single, 'w1', ['w1|' + rootKey(`${C}/repos/loom/worktrees/fix-a`), 'w1|' + taskKey('fix-a')]), rootKey(`${C}/repos/loom/worktrees/fix-a`));
  assert.equal(switcherKey(single, 'w2', ['w1|' + rootKey(`${C}/repos/loom/worktrees/fix-a`)]), taskKey('fix-a'));
  const retired = switcherContexts(buildTree({ ...w, tasks: w.tasks.map((x) => ({ ...x, retired: x.name === 'fix-a' })) }, { focus: new Set(w.focus), includeRetired: true }));
  assert.equal(retired.find((r) => r.key === taskKey('fix-a')).sub, '已退役 · loom');
});

test('with a query, recent use and the current workspace add to the fuzzy score', () => {
  const ws1 = { id: 'w1' }, ws2 = { id: 'w2' };
  const row = (key, score, ws = ws1) => ({ it: { key }, ws, score });
  // No query: recent first, then the current workspace, else input order.
  assert.deepEqual(rankSwitcher([row('a', 0), row('b', 0), row('c', 0, ws2), row('d', 0)], { mru: ['w1|d', 'w1|b'], wsId: 'w2' }).map((r) => r.it.key), ['d', 'b', 'c', 'a']);
  // A recent context with a slightly weaker match wins …
  assert.deepEqual(rankSwitcher([row('best', 30), row('recent', 24)], { q: 'x', mru: ['w1|recent'] }).map((r) => r.it.key), ['recent', 'best']);
  // … a far better match still beats a weak recent one.
  assert.deepEqual(rankSwitcher([row('best', 30), row('recent', 10)], { q: 'x', mru: ['w1|recent'] }).map((r) => r.it.key), ['best', 'recent']);
  // Beyond the top 10 recent entries there is no bonus.
  const mru = Array.from({ length: 10 }, (_, i) => 'w1|m' + i).concat('w1|late');
  assert.deepEqual(rankSwitcher([row('fresh', 30), row('late', 29)], { q: 'x', mru }).map((r) => r.it.key), ['fresh', 'late']);
  // Equal scores: the current workspace first.
  assert.deepEqual(rankSwitcher([row('other', 20, ws2), row('here', 20)], { q: 'x', wsId: 'w1' }).map((r) => r.it.key), ['here', 'other']);
  assert.deepEqual(rankSwitcher([row('other', 20, ws2), row('here', 20)], { q: 'x', wsId: 'w2' }).map((r) => r.it.key), ['other', 'here']);
  // A merged row counts a recent use of either of its keys.
  const merged = { it: { key: 't', keys: ['t', 'r'] }, ws: ws1, score: 20 };
  assert.equal(rankSwitcher([row('z', 25), merged], { q: 'x', mru: ['w1|r'] })[0], merged);
});

// Keystrokes for a frequently used context among many similar task names:
// ⌘K + the shortest name prefix that puts it first + ↵. The old order (fuzzy
// only, task and worktree rows separate) is reproduced from allContexts +
// searchContexts.
test('frequently used contexts need fewer keystrokes', () => {
  const names = [];
  for (const p of ['fix', 'feat', 'run_202611', 'argo', 'perf']) for (let i = 0; i < 40; i++) names.push(`${p}-${['ws', 'web', 'wire', 'warm', 'wait'][i % 5]}-${['manage', 'mux', 'map', 'mode', 'menu', 'mark', 'meta', 'merge'][i % 8]}${i}`);
  const w = workspace('w1', names);
  const t = tree(w);
  const used = ['fix-ws-manage0', 'perf-web-mux1', 'feat-wire-map2', 'argo-warm-mode3', 'run_202611-wait-menu4'];
  const mru = used.map((n) => 'w1|' + taskKey(n));
  const oldFirst = (q) => searchContexts(allContexts(t), q).map((r) => r.it.key)[0];
  const newFirst = (q) => rankSwitcher(searchContexts(switcherContexts(t), q).map((r) => ({ ...r, ws: w })), { q, mru, wsId: 'w1' }).map((r) => r.it.key)[0];
  const keys = (first, n) => { for (let k = 1; k <= n.length; k++) if (first(n.slice(0, k)) === taskKey(n)) return 1 + k + 1; return Infinity; };
  let before = 0, after = 0;
  for (const n of used) {
    const b = keys(oldFirst, n), a = keys(newFirst, n);
    assert.ok(a <= b, `${n}: ${a} > ${b}`);
    assert.ok(a <= 4, `${n}: ${a} keys`);
    before += b; after += a;
  }
  assert.ok(after < before, `${after} vs ${before}`);
});
