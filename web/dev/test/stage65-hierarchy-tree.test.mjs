import test from 'node:test';
import assert from 'node:assert/strict';
import {
  teamTreeRows,
  teamNodeKey,
  familyKey,
  levelBadge,
  subtreeRollup,
  memberBreadcrumb,
  cascadeStopTargets,
} from '../../js/team-model.js';
import { boardTreeRows, boardLevelBadge, reviewCell, ldReviewState } from '../../js/board-model.js';
import { groupRaceMembers, raceGroupOf } from '../../js/race-model.js';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);

function makeTaskMember(id, parentId, depth, state, outcome = 'running', extra = {}) {
  return {
    id: 'task:' + id,
    name: extra.name || id,
    parentId,
    depth,
    status: state === 'done' ? 'complete' : state === 'failed' ? 'error' : 'active',
    started: '2026-12-20T01:00:00Z',
    ended: state === 'done' || state === 'failed' ? '2026-12-20T01:05:00Z' : '0001-01-01T00:00:00Z',
    subtreeUsage: extra.subtreeUsage || null,
    task: {
      id,
      taskID: extra.taskID || id,
      latest: extra.latest || id,
      round: extra.round || 1,
      rounds: extra.rounds || 1,
      cli: extra.cli || 'claude',
      role: extra.role || 'coder',
      autonomy: 'full',
      workdir: '/repo',
      state,
      outcome,
      question: extra.question || null,
      report: state === 'done' ? { status: 'done', summary: 'done ' + id, changed: [], commits: [], verified: [{ cmd: 'true', ok: true }], assumptions: [], blockers: [] } : null,
    },
  };
}

test('teamTreeRows builds L1->L2->L3 hierarchy, computes subtree rollups with cost, and folds subtrees cleanly', () => {
  const members = [
    makeTaskMember('l1-a', 'lead-0', 1, 'running', 'running', {
      name: '网关改造子负责人',
      role: 'sub-leader',
      subtreeUsage: { tokensKnown: true, tokensTotal: 42000, costKnown: true, cost: 0.45, currency: 'USD' },
    }),
    makeTaskMember('l2-a1', 'task:l1-a', 2, 'running', 'running', { name: '协议层实现' }),
    makeTaskMember('l3-a1', 'task:l2-a1', 3, 'done', 'blocked', {
      name: '边界确认',
      question: { id: 'l3-a1:r0:1', question: { text: '是否兼容旧字段？', blocking: true } },
    }),
    makeTaskMember('l2-a2', 'task:l1-a', 2, 'done', 'reported_done', { name: '单测验证' }),
    makeTaskMember('l1-b', 'lead-0', 1, 'done', 'reported_done', { name: '独立文档整理' }),
  ];

  const expanded = teamTreeRows(members, 'run-1', { leadId: 'lead-0' });
  assert.deepEqual(expanded.map((r) => [r.id, r.treeDepth, r.hasChildren]), [
    ['task:l1-a', 1, true],
    ['task:l2-a1', 2, true],
    ['task:l3-a1', 3, false],
    ['task:l2-a2', 2, false],
    ['task:l1-b', 1, false],
  ]);
  assert.equal(expanded[0].subtree.total, 3);
  assert.equal(expanded[0].subtree.running, 1);
  assert.equal(expanded[0].subtree.waiting, 1);
  assert.equal(expanded[0].subtree.done, 1);
  assert.equal(expanded[0].subtree.tone, 'warn');
  assert.match(expanded[0].subtree.text, /子树 3.*1 待处理.*\$0\.45/);
  assert.equal(expanded[0].subtree.primaryBlockedId, 'task:l3-a1');

  // Collapse l1-a: hides l2-a1, l3-a1, l2-a2 while keeping l1-a's rollup intact!
  const collapsed = new Set([teamNodeKey('run-1', 'task:l1-a')]);
  const folded = teamTreeRows(members, 'run-1', { leadId: 'lead-0', collapsed });
  assert.deepEqual(folded.map((r) => r.id), ['task:l1-a', 'task:l1-b']);
  assert.equal(folded[0].collapsed, true);
  assert.equal(folded[0].subtree.total, 3);

  // Standalone subtreeRollup helper & levelBadge guard:
  const r = subtreeRollup(members, 'task:l1-a', { leadId: 'lead-0' });
  assert.equal(r.total, 3);
  assert.equal(levelBadge({ depth: 3 })?.text, 'L3');
  assert.equal(levelBadge({ depth: null, treeDepth: 2 }), null);

  // Multi-round parent with expanded history AND collapsed subtree keeps child attached to latest round!
  const multiRound = [
    makeTaskMember('l1-r1', 'lead-0', 1, 'done', 'reported_done', { taskID: 'l1-r1', latest: 'l1-r2', round: 1, rounds: 2 }),
    makeTaskMember('l1-r2', 'lead-0', 1, 'running', 'running', { taskID: 'l1-r1', latest: 'l1-r2', round: 2, rounds: 2 }),
    makeTaskMember('l2-from-r1', 'task:l1-r1', 2, 'running', 'running'),
  ];
  const histExpanded = new Set([familyKey('run-m', multiRound[1])]);
  const l1Folded = new Set([teamNodeKey('run-m', 'task:l1-r2')]);
  const multiRows = teamTreeRows(multiRound, 'run-m', { leadId: 'lead-0', collapsed: l1Folded, expandedFamilies: histExpanded });
  assert.deepEqual(multiRows.map((x) => [x.id, !!x.history, x.hasChildren]), [
    ['task:l1-r2', false, true],
    ['task:l1-r1', true, false],
  ]);
  assert.equal(multiRows[0].subtree.total, 1);
  assert.equal(multiRows[1].isLastChild, true);
});

test('memberBreadcrumb and cascadeStopTargets handle L0->L1->L2->L3 and unrecorded gaps', () => {
  const members = [
    makeTaskMember('l1', 'lead-0', 1, 'running'),
    makeTaskMember('l2', 'task:l1', 2, 'running'),
    makeTaskMember('l3', 'task:l2', 3, 'queued'),
    makeTaskMember('legacy', null, null, 'done', 'reported_done'),
  ];
  const crumbs = memberBreadcrumb(members, 'task:l3', { leadId: 'lead-0', leadName: '主 Agent' });
  assert.deepEqual(crumbs.map((c) => [c.levelText, c.id, c.isCurrent]), [
    ['L0', 'lead-0', false],
    ['L1', 'task:l1', false],
    ['L2', 'task:l2', false],
    ['L3', 'task:l3', true],
  ]);
  const legacyCrumbs = memberBreadcrumb(members, 'task:legacy', { leadId: 'lead-0' });
  assert.equal(legacyCrumbs[1].unknown, true);
  assert.equal(legacyCrumbs[1].name, '上级未记录');

  // Opening Lead itself returns [] (no duplicate '上级未记录' breadcrumb).
  assert.deepEqual(memberBreadcrumb([{ id: 'lead-0', lead: true, depth: 0 }, ...members], 'lead-0', { leadId: 'lead-0' }), []);

  // Pruned parent (task:l2 omitted from roster while task:l3 has recorded parentId='task:l2' & depth=3)
  // still produces a clickable L2 crumb rather than '上级未记录'!
  const prunedCrumbs = memberBreadcrumb([members[0], members[2]], 'task:l3', { leadId: 'lead-0' });
  assert.equal(prunedCrumbs.some((c) => c.id === 'task:l2' && c.levelText === 'L2' && !c.unknown), true);
  assert.equal(prunedCrumbs.some((c) => c.name === '上级未记录'), false);

  const stopSet = cascadeStopTargets(members, 'task:l1');
  assert.equal(stopSet.activeCount, 2);
  assert.deepEqual(stopSet.descendants.map((d) => d.id), ['task:l2', 'task:l3']);
});

test('boardTreeRows, boardLevelBadge, reviewCell stale warning, and groupRaceMembers subtree cohesion', () => {
  const rows = [
    { family: 'l1-a', latest: 'l1-a', name: 'L1 A', parentTaskId: '', level: 1, state: 'done', outcome: 'reported_done', review: { state: 'accepted', head: '1234567890abcdef', tree_sha: 'abcdef1234567890' }, reviewStale: true, reviewStaleReason: '代码树已变' },
    { family: 'l1-b', latest: 'l1-b', name: 'L1 B', parentTaskId: '', level: 1, state: 'done', outcome: 'reported_done' },
    { family: 'l2-a1', latest: 'l2-a1', name: 'L2 under A', parentTaskId: 'l1-a', level: 2, state: 'done', outcome: 'reported_done' },
  ];
  const ordered = boardTreeRows(rows);
  assert.deepEqual(ordered.map((r) => [r.family, r.treeDepth, boardLevelBadge(r)]), [
    ['l1-a', 0, 'L1'],
    ['l2-a1', 1, 'L2'],
    ['l1-b', 0, 'L1'],
  ]);
  // ldReviewState stays 'accepted' while reviewCell warns about stale TreeSHA!
  assert.equal(ldReviewState(rows[0]), 'accepted');
  const cell = reviewCell(rows[0]);
  assert.equal(cell.tone, 'warn');
  assert.equal(cell.text, '已验收（已失效）');
  assert.match(cell.title, /代码树已变/);

  // Race grouping keeps a racer's L2 child attached to its racer!
  const raceList = [
    { id: 'lead-0' },
    { id: 'task:r1', treeDepth: 1, task: { race: { id: 'race-1' } } },
    { id: 'task:r1-child', treeDepth: 2 },
    { id: 'task:other', treeDepth: 1 },
    { id: 'task:r2', treeDepth: 1, task: { race: { id: 'race-1' } } },
  ];
  const orderedRace = groupRaceMembers(raceList);
  assert.deepEqual(orderedRace.map((x) => x.id), [
    'lead-0', 'task:r1', 'task:r1-child', 'task:r2', 'task:other',
  ]);
  // r1-child inherits race-1 group so renderSessionView keeps one .team-group container!
  assert.equal(raceGroupOf(orderedRace, orderedRace[2])?.key, 'race:race-1');
  assert.equal(raceGroupOf(orderedRace, orderedRace[2])?.count, 2);
});

test('SessionInfo renders interactive collapsible L1->L2->L3 tree, rollup pills, and clickable member breadcrumbs', async (t) => {
  const members = [
    makeTaskMember('l1', 'root', 1, 'running', 'running', { name: 'L1 子负责人', role: 'sub-leader' }),
    makeTaskMember('l2', 'task:l1', 2, 'running', 'running', { name: 'L2 实现节点' }),
    makeTaskMember('l3', 'task:l2', 3, 'done', 'reported_done', { name: 'L3 验证叶节点' }),
  ];
  const f = await teamFixture({ members });
  const p = f.createPane();
  t.after(() => p.dispose());
  await flush();

  // Verify count-pill = 3 non-history members and all 3 rows rendered initially.
  const countPill = () => p.body.querySelector('.count-pill')?.textContent;
  assert.equal(countPill(), '3');
  assert.ok(byKey(p, 'member:task:l1'));
  assert.ok(byKey(p, 'member:task:l2'));
  assert.ok(byKey(p, 'member:task:l3'));
  assert.equal(byKey(p, 'member:task:l3').style.paddingLeft, '50px');
  assert.ok(byKey(p, 'member:task:l1').querySelector('.subtree-pill'));

  // Click L1's tree-toggle to collapse L2 & L3 while keeping count-pill === '3'!
  const toggleL1 = byKey(p, 'toggle:task:l1');
  assert.ok(toggleL1);
  assert.equal(toggleL1.getAttribute('aria-expanded'), 'true');
  f.dispatch(toggleL1, 'click');
  assert.equal(countPill(), '3');
  assert.equal(byKey(p, 'member:task:l2'), null);
  assert.equal(byKey(p, 'member:task:l3'), null);
  assert.equal(byKey(p, 'toggle:task:l1').getAttribute('aria-expanded'), 'false');

  // Click again to expand, then open L3 detail and verify L0 › L1 › L2 › L3 breadcrumb!
  f.dispatch(byKey(p, 'toggle:task:l1'), 'click');
  assert.ok(byKey(p, 'member:task:l3'));
  f.dispatch(byKey(p, 'member:task:l3'), 'click');
  await flush();

  const backRow = p.body.querySelector('.asp-back-row');
  const backBtn = backRow?.querySelector('.btn');
  assert.equal(backBtn?.dataset?.key, 'member-back', 'Back button stays the sole .btn in .asp-back-row');
  const nav = p.body.querySelector('.member-breadcrumb');
  assert.ok(nav, 'breadcrumb nav rendered');
  assert.match(nav.textContent, /L0主 Agent›L1L1 子负责人›L2L2 实现节点›L3L3 验证叶节点/);
  const crumbLinks = nav.querySelectorAll('.crumb-link');
  assert.equal(crumbLinks.length, 3);
  // Click L1 breadcrumb link -> navigates directly to task:l1!
  f.dispatch(crumbLinks[1], 'click');
  await flush();
  assert.equal(p.selected, 'task:l1');
});
