// Worktree model decisions (docs/api.md v1.44): filters, status text,
// removal plans and formatting. Pure functions only.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/worktrees-model.js';
import * as PM from '../../js/worktree-precheck-model.js';

const entry = (over = {}) => ({
  path: '/x/wt', repo: '/x/repo', repoName: 'repo', branch: 'feat', head: 'abc',
  main: false, merged: true, base: 'main', baseCommit: 'abc', ahead: 0, behind: 0,
  tracked: 0, untracked: 0, changedFiles: [], safe: true, locked: false, prunable: false,
  missing: false, running: false, associations: [], projectIds: ['p1'], projectNames: ['项目一'],
  ...over,
});

test('filters classify safe, dirty, unmerged and stale entries', () => {
  const list = [
    entry(),
    entry({ safe: false, tracked: 1, changedFiles: ['a.txt'] }),
    entry({ safe: false, merged: false, ahead: 2 }),
    entry({ safe: false, prunable: true, missing: true }),
    entry({ safe: false, locked: true }),
  ];
  const ids = (f) => M.filterEntries(list, f).map((e) => e.path + ':' + e.tracked + ':' + !!e.prunable + ':' + !!e.locked);
  assert.equal(M.filterEntries(list, 'all').length, 5);
  assert.equal(M.filterEntries(list, 'safe').length, 1);
  assert.equal(M.filterEntries(list, 'dirty').length, 1);
  assert.equal(M.filterEntries(list, 'unmerged').length, 1);
  assert.equal(M.filterEntries(list, 'invalid').length, 1);
  assert.deepEqual(ids('safe'), ['/x/wt:0:false:false']);
});

test('counts and summary match the listed rows', () => {
  const list = [entry(), entry({ safe: false, tracked: 1 }), entry({ safe: false, prunable: true, missing: true }), entry({ safe: false, running: true })];
  const c = M.counts(list);
  assert.deepEqual(c, { total: 4, safe: 1, safeIgnored: 0, dirty: 1, unmerged: 0, invalid: 1, running: 1, locked: 0, stale: 0, staleIgnored: 0, mergedDirty: 1 });
  assert.match(M.summaryText(list), /共 4 个/);
  assert.match(M.summaryText(list), /可安全删除 1 个/);
});

test('status text prefers the blocking reason', () => {
  assert.equal(M.statusText(entry({ main: true })), '主检出');
  assert.equal(M.statusText(entry({ prunable: true, missing: true })), '失效');
  assert.equal(M.statusText(entry({ locked: true })), '已锁');
  assert.equal(M.statusText(entry({ running: true })), '运行中');
  assert.equal(M.statusText(entry({ safe: false, tracked: 1 })), '有改动');
  assert.equal(M.statusText(entry({ safe: false, merged: false })), '未合入');
  assert.equal(M.statusText(entry()), '可安全删除');
});

test('removal plans block main, locked, running and stale entries', () => {
  assert.match(M.removalPlan(entry({ main: true })).blocked, /主检出/);
  assert.match(M.removalPlan(entry({ locked: true })).blocked, /锁定/);
  assert.match(M.removalPlan(entry({ running: true })).blocked, /运行中/);
  assert.match(M.removalPlan(entry({ prunable: true })).blocked, /清理/);
  const safe = M.removalPlan(entry());
  assert.equal(safe.blocked, '');
  assert.equal(safe.force, false);
});

test('a forced plan lists files and unmerged commits', () => {
  const plan = M.removalPlan(entry({ safe: false, tracked: 1, untracked: 1, changedFiles: ['a.txt', 'b.txt'], changedFilesTruncated: true, merged: false, ahead: 3 }));
  assert.equal(plan.force, true);
  assert.deepEqual(plan.files, ['a.txt', 'b.txt']);
  assert.equal(plan.filesMore, true);
  assert.equal(plan.unmergedCommits, 3);
  assert.ok(plan.reasons.some((r) => r.includes('未合入')));
});

test('non-Git keep reasons require an explicit per-row review, not a Git force', () => {
  const e = entry({
    safe: false, gitSafe: true, stale: false, gitStale: true,
    keepReasons: [
      { kind: 'editor', label: '1 个未保存的编辑器修改', items: [{ label: 'a.go · 当前标签' }] },
      { kind: 'review', label: '2 条未解决审阅评论（1 条未发送）', items: [{ label: 'a.go:3 · pending · 未发送' }] },
      { kind: 'link', label: '关联 1 个 Tracker 需求', items: [{ label: 'TTMP story#42 · 清理保护' }] },
      { kind: 'context', label: '最近打开的 1 个终端上下文', items: [{ label: 'feat · 2 个终端标签' }] },
    ],
  });
  const plan = M.removalPlan(e);
  assert.equal(plan.blocked, '');
  assert.equal(plan.force, false);
  assert.equal(plan.protected, true);
  assert.deepEqual(plan.groups.map((g) => g.kind), ['editor', 'review', 'link', 'context']);
  assert.equal(M.statusText(e), '需复核');
  assert.ok(M.batchPlan([e], 'all').entries.includes(e));
  assert.ok(M.batchPlan([e], 'stale').entries.includes(e));
  assert.equal(M.removalPlan(entry({ ...e, gitSafe: false, tracked: 1 })).force, true);
});

test('MR protection keeps only open or draft; merged and closed stay batch-deletable', () => {
  const base = { id: 'mr-77', number: 77, title: '清理保护', url: 'https://example.invalid/mr/77' };
  for (const [name, mr, keep] of [
    ['open', { ...base, status: 'open' }, true],
    ['draft', { ...base, status: 'open', draft: true }, true],
    ['merged', { ...base, status: 'merged' }, false],
    ['closed', { ...base, status: 'closed' }, false],
    ['missing status', { ...base }, true],
  ]) {
    const reason = M.mrKeepReason(mr);
    assert.equal(!!reason, keep, name);
    assert.equal(M.hasProtection({ keepReasons: reason ? [reason] : [] }), keep, name + ' default decision');
    if (keep) {
      assert.equal(reason.kind, 'link', name);
      assert.match(reason.label, /!77/, name);
      if (mr.draft) assert.match(reason.label, /草稿/, name);
      if (!mr.status) assert.match(reason.label, /open/, name);
    }
  }
});

test('adopted and unreadable worktrees stay blocked and out of every batch', () => {
  const adopted = entry({ adopted: true, safe: false, gitSafe: false });
  assert.match(M.removalPlan(adopted).blocked, /接管.*不删除/);
  assert.equal(M.statusText(adopted), '接管保留');
  assert.equal(M.batchPlan([adopted], 'all').entries.length, 0);
  const unknown = entry({ safe: false, gitSafe: true, protectionError: 'editor disconnected' });
  assert.match(M.removalPlan(unknown).blocked, /暂不删除/);
  assert.equal(M.batchPlan([unknown], 'all').entries.length, 0);
});

test('formatting helpers are stable', () => {
  assert.equal(M.humanSize(null), '—');
  assert.equal(M.humanSize(900), '900 B');
  assert.match(M.humanSize(1536), /1\.5 KB/);
  assert.equal(M.changeText(entry()), '干净');
  assert.equal(M.changeText(entry({ tracked: 2, untracked: 1 })), '2 已跟踪 / 1 未跟踪');
  assert.equal(M.relativeBase(entry({ merged: true, ahead: 2, behind: 1 })), '已合入 +2 −1');
  assert.equal(M.relativeBase(entry({ main: true })), '—');
  assert.match(M.associationText(entry({ associations: [{ label: '任务 A', running: true }] })), /运行中/);
});

test('ignored files are shown and need a separate confirmation wording', () => {
  const e = entry({ ignored: 7, ignoredSample: ['.env.local', 'node_modules/'] });
  assert.equal(M.hasIgnored(e), true);
  assert.equal(M.ignoredText(e), '包含 7 个被 .gitignore 忽略的文件（如 .env.local、node_modules/…），删除后无法恢复');
  assert.equal(M.changeText(e), '干净 · 忽略 7');
  const plan = M.removalPlan(e);
  assert.equal(plan.ignored, 7);
  assert.deepEqual(plan.ignoredSample, ['.env.local', 'node_modules/']);
  assert.match(plan.ignoredText, /删除后无法恢复/);
  // Still safe: only the second confirmation stands between it and deletion.
  assert.equal(plan.force, false);
  const c = M.counts([e]);
  assert.deepEqual([c.safe, c.safeIgnored], [1, 1]);
  // Without a sample the sentence still stands on its own.
  assert.equal(M.ignoredText({ ignored: 1 }), '包含 1 个被 .gitignore 忽略的文件，删除后无法恢复');
  // Entries without ignored files keep the old wording.
  assert.equal(M.hasIgnored(entry()), false);
  assert.equal(M.ignoredText(entry()), '');
});

test('project lookup prefers the open project', () => {
  const e = entry({ projectIds: ['p1', 'p2'] });
  assert.equal(M.projectFor(e, 'p2'), 'p2');
  assert.equal(M.projectFor(e, 'p9'), 'p1');
  assert.equal(M.projectFor(entry({ projectIds: [] }), 'p1'), '');
});


test('branch outcome matches the requested deletion and merge status', () => {
  assert.match(M.branchRemovalText(entry(), false), /会保留/);
  assert.match(M.branchRemovalText(entry(), true), /会一起删除/);
  assert.match(M.branchRemovalText(entry({ merged: false, ahead: 1 }), true), /会保留/);
  assert.match(M.branchRemovalText(entry({ branch: 'main' }), true), /基准分支，会保留/);
});

// W-07: 「陈旧可删」 only narrows safe; 「已合入但有改动」 is review-only.
test('stale preset never includes an entry the server did not call safe', () => {
  const list = [
    entry({ path: '/a', stale: true }),
    entry({ path: '/b', stale: false }),
    entry({ path: '/c', stale: true, safe: false, tracked: 2 }), // inconsistent payload
    entry({ path: '/d', stale: true, safe: false, merged: false, ahead: 1 }),
    entry({ path: '/e', stale: true, ignored: 3 }),
  ];
  assert.deepEqual(M.filterEntries(list, 'stale').map((e) => e.path), ['/a', '/e']);
  const plan = M.batchPlan(list, 'stale');
  assert.equal(plan.kind, 'stale');
  assert.deepEqual(plan.entries.map((e) => e.path), ['/a', '/e']);
  const c = M.counts(list);
  assert.equal(c.stale, 2);
  assert.equal(c.staleIgnored, 1);
  assert.deepEqual(M.batchPlan(list, 'all').entries.map((e) => e.path), ['/a', '/b', '/e']);
});

test('merged-but-dirty preset lists merged worktrees with changes and offers no batch', () => {
  const list = [
    entry({ path: '/clean' }),
    entry({ path: '/md', safe: false, tracked: 3, changedFiles: ['a', 'b', 'c'] }),
    entry({ path: '/mu', safe: false, untracked: 1 }),
    entry({ path: '/unmerged-dirty', safe: false, merged: false, tracked: 1 }),
    entry({ path: '/main', main: true, tracked: 1, safe: false }),
    entry({ path: '/gone', safe: false, missing: true, prunable: true, tracked: 1 }),
  ];
  assert.deepEqual(M.filterEntries(list, 'mergedDirty').map((e) => e.path), ['/md', '/mu']);
  const plan = M.batchPlan(list, 'mergedDirty');
  assert.equal(plan.kind, 'none');
  assert.deepEqual(plan.entries, []);
  assert.match(plan.reason, /不提供批量删除/);
});

test('search, sort and grouping', () => {
  const list = [
    entry({ path: '/r/a/main', repo: '/r/a/main', repoName: 'alpha', main: true, branch: 'master', lastCommit: '2026-10-01T00:00:00Z', sizeBytes: 5 }),
    entry({ path: '/r/a/worktrees/fix-x', repo: '/r/a/main', repoName: 'alpha', branch: 'fix/x', lastCommit: '2026-11-01T00:00:00Z', sizeBytes: 10 }),
    entry({ path: '/r/a/worktrees/old', repo: '/r/a/main', repoName: 'alpha', branch: 'old', lastCommit: '2026-09-01T00:00:00Z', sizeBytes: null }),
    entry({ path: '/r/a/worktrees/nodate', repo: '/r/a/main', repoName: 'alpha', branch: 'nd', lastCommit: '', sizeBytes: 99 }),
    entry({ path: '/r/b/main', repo: '/r/b/main', repoName: 'beta', main: true, branch: 'main' }),
    entry({ path: '/r/b/worktrees/fix-y', repo: '/r/b/main', repoName: 'beta', branch: 'fix/y' }),
  ];
  assert.deepEqual(M.searchEntries(list, 'FIX').map((e) => e.path), ['/r/a/worktrees/fix-x', '/r/b/worktrees/fix-y']);
  assert.deepEqual(M.searchEntries(list, 'beta fix').map((e) => e.path), ['/r/b/worktrees/fix-y']);
  assert.equal(M.searchEntries(list, '  ').length, list.length);
  assert.deepEqual(M.searchEntries(list, 'fix/x').map((e) => e.branch), ['fix/x']);

  const groups = M.groupEntries(list);
  assert.deepEqual(groups.map((g) => [g.name, g.entries.length]), [['alpha', 4], ['beta', 2]]);
  const a = groups[0].entries;
  assert.deepEqual(M.sortEntries(a, 'recent').map((e) => e.branch), ['master', 'fix/x', 'old', 'nd']);
  assert.deepEqual(M.sortEntries(a, 'oldest').map((e) => e.branch), ['master', 'old', 'fix/x', 'nd']);
  assert.deepEqual(M.sortEntries(a, 'size').map((e) => e.branch), ['master', 'nd', 'fix/x', 'old']);
  assert.deepEqual(M.sortEntries(a, 'path').map((e) => e.branch), ['master', 'fix/x', 'old', 'nd']);
  assert.ok(M.SORTS.some((x) => x.id === 'recent') && M.FILTERS.some((f) => f.id === 'stale') && M.FILTERS.some((f) => f.id === 'mergedDirty'));
});

// WS-1: the batch request names exactly the confirmed rows.
test('batch request carries the confirmed paths only', () => {
  const rows = [entry({ path: '/a' }), entry({ path: '/b', ignored: 2 })];
  assert.deepEqual(M.batchRequest(rows.slice(0, 1), { staleOnly: true }), { deleteBranch: false, includeIgnored: false, staleOnly: true, paths: ['/a'], expectedHeads: { '/a': 'abc' } });
  assert.deepEqual(M.batchRequest(rows.slice(1), { includeIgnored: true, deleteBranch: true }).paths, ['/b']);
  assert.deepEqual(M.batchRequest(rows.slice(1), { includeIgnored: true, deleteBranch: true }).expectedHeads, { '/b': 'abc' });
  assert.deepEqual(M.batchRequest([], {}).expectedHeads, {});
});

// W-08: a likely squash merge is said so, and stays unsafe.
test('squash-merged hint keeps the entry unmerged and unsafe', () => {
  const e = entry({ safe: false, merged: false, ahead: 2, squashMerged: true });
  assert.equal(M.statusText(e), '可能已 squash 合入');
  assert.ok(M.isUnmerged(e) && !M.matches(e, 'safe'));
  assert.ok(M.removalPlan(e).reasons.some((r) => r.includes('可能已 squash 合入')));
});

// BG3-03: an initialising worktree shows why and offers no delete at all.
// BG132-01: so does one whose initialisation state loomd cannot read.
test('initialising worktrees cannot be deleted', () => {
  for (const [extra, text, blocked] of [
    [{}, '初始化中', '正在初始化，等初始化结束再删除'],
    [{ setupState: 'unknown', setupError: '工作树初始化状态未知：读取 x 失败' }, '初始化状态未知', '工作树初始化状态未知：读取 x 失败，暂不删除'],
  ]) {
    const e = entry({ safe: false, initializing: true, ...extra });
    assert.equal(M.statusText(e), text);
    assert.equal(M.removalPlan(e).blocked, blocked);
  }
});

// BG80-01: the prune dialog lists stale records; an unreferenced HEAD is only
// sent when its rescue box is ticked, and then always with rescue.
test('prune plan and request', () => {
  const list = [
    entry({ path: '/main', main: true, missing: true }),
    entry({ path: '/ok' }),
    entry({ path: '/gone', missing: true, prunable: true, branch: 'feat' }),
    entry({ path: '/lost', missing: true, prunable: true, branch: '', head: '0123456789abcdef', unreferenced: true }),
  ];
  const plan = M.prunePlan(list);
  assert.deepEqual(plan, [
    { path: '/gone', what: '分支 feat', unreferenced: false },
    { path: '/lost', what: '分离 HEAD 01234567', unreferenced: true },
  ]);
  assert.deepEqual(M.pruneRequest(plan), { paths: ['/gone'], rescue: [] });
  assert.deepEqual(M.pruneRequest(plan, new Set(['/lost'])), { paths: ['/gone', '/lost'], rescue: ['/lost'] });
});

// FT139-01: the 「已保存的提交」 filter's rows and text; no batch delete.
test('saved commits rows', () => {
  const list = [
    { repo: '/r/pack', repoName: 'pack', name: 'fix-skip-3f2a91c0', worktree: 'fix-skip', commit: '3f2a91c0aaaa', subject: '修跳过时长', time: '2026-11-03T10:00:00Z', base: 'origin/master', ahead: 2 },
    { repo: '/r/ether', repoName: 'ether', name: 'trace-[1]-0011aabb', worktree: 'trace-[1]', commit: '0011aabbcc', subject: 'probe', time: '2026-11-05T10:00:00Z', base: 'master', ahead: 0 },
  ];
  assert.deepEqual(M.rescuedRows(list, '').map((r) => r.repoName), ['ether', 'pack']);
  assert.deepEqual(M.rescuedRows(list, 'PACK 跳过').map((r) => r.name), ['fix-skip-3f2a91c0']);
  assert.deepEqual(M.rescuedRows(list, '[1]').map((r) => r.repoName), ['ether']);
  const now = Date.parse('2026-11-06T10:00:00Z');
  assert.equal(M.rescueText(list[0], now), '3f2a91c0a · 修跳过时长 · 3 天前 · 领先 origin/master 2 个提交');
  assert.match(M.rescueText(list[1], now), /已在 master 里$/);
  assert.equal(M.batchPlan([], 'rescued').kind, 'none');
});

// 2026-11: processes outside Argo working in a worktree. An Agent blocks the
// delete; any other process asks for the explicit (forced) confirmation; the
// idle time and host are shown next to the command.
test('occupants: agent blocks, other processes need confirmation', () => {
  const withOccupants = (list) => entry({ safe: false, gitSafe: false, occupants: list });
  const agent = { pid: 4242, command: 'claude', agent: true, engine: 'claude', host: 'terminal', idleSeconds: 120 };
  const shell = { pid: 4343, command: 'sleep', host: 'background', idleSeconds: -1 };

  assert.equal(M.occupantText(agent), 'claude · pid 4242 · 终端 · 空闲 2 分钟');
  assert.equal(M.occupantText(shell), 'sleep · pid 4343 · 后台 · 空闲时长未知');
  assert.equal(M.hostLabel('vscode'), 'VS Code');
  assert.equal(M.hostLabel('weird'), 'weird');
  assert.equal(M.idleText(0), '刚刚活动');
  assert.equal(M.idleText(59), '空闲 59 秒');
  assert.equal(M.idleText(7200), '空闲 2 小时');
  assert.equal(M.idleText(172800), '空闲 2 天');
  assert.equal(M.idleText(undefined), '');

  const agentEntry = withOccupants([agent]);
  assert.equal(M.statusText(agentEntry), '运行中');
  assert.match(M.removalPlan(agentEntry).blocked, /正在运行的 Agent：claude · pid 4242/);
  assert.equal(M.removalPlan(agentEntry).force, false);

  const shellEntry = withOccupants([shell]);
  assert.equal(M.statusText(shellEntry), '有进程占用');
  const plan = M.removalPlan(shellEntry);
  assert.equal(plan.blocked, '');
  assert.equal(plan.force, true);
  // The row shows the occupants as chips, the review dialog as a group; the
  // one-line reason list does not repeat them.
  assert.equal(plan.reasons.some((r) => r.includes('工作树里有其他进程')), false);
  const processGroup = plan.groups.find((g) => g.kind === 'process');
  assert.equal(processGroup?.label, '工作树里的进程');
  assert.match(processGroup.reasons[0], /工作树里有其他进程：sleep · pid 4343/);
  assert.equal(M.occupantSummary([agent, shell]), 'claude · pid 4242 · 终端 · 空闲 2 分钟；sleep · pid 4343 · 后台 · 空闲时长未知');
  assert.deepEqual(M.agentOccupants(agentEntry).map((o) => o.pid), [4242]);
  assert.deepEqual(M.otherOccupants(agentEntry), []);
});

// A process table that could not be read is said so; it is not "no occupants"
// and it does not make the row permanently undeletable.
test('occupants: unknown is named, not treated as empty or blocking', () => {
  const e = entry({ safe: false, gitSafe: false, occupantsUnknown: true });
  assert.equal(M.statusText(e), '占用情况未知');
  assert.equal(M.statusTone(e), 'warn');
  const plan = M.removalPlan(e);
  assert.equal(plan.blocked, '');
  assert.equal(plan.force, true);
  assert.equal(plan.occupantsUnknown, true);
  assert.equal(M.hasOccupants(e), false);
  assert.deepEqual(M.batchPlan([e], 'all').entries, []);
});

test('rescuedRows and sortEntries do not mutate caller arrays and handle toString/sizeBytes:0/NaN safely', () => {
  const rescued = [
    { repo: '/r/a', repoName: 'a', name: 'old', subject: 's1', time: '2026-11-01T00:00:00Z' },
    { repo: '/r/b', repoName: 'b', name: 'new', subject: 's2', time: '2026-11-05T00:00:00Z' },
  ];
  const sortedRescued = M.rescuedRows(rescued, '');
  assert.deepEqual(sortedRescued.map((r) => r.name), ['new', 'old']);
  assert.deepEqual(rescued.map((r) => r.name), ['old', 'new'], 'caller rescued array order stays intact');

  const list = [
    entry({ path: '/z', branch: 'z', sizeBytes: null, lastCommit: '' }),
    entry({ path: '/zero', branch: 'zero', sizeBytes: 0, lastCommit: '2026-10-01T00:00:00Z' }),
    entry({ path: '/big', branch: 'big', sizeBytes: 42, lastCommit: '2026-11-01T00:00:00Z' }),
    entry({ path: '/undef', branch: 'undef', sizeBytes: undefined, lastCommit: 'not-a-date' }),
  ];
  const origPaths = list.map((e) => e.path);

  const byPath = M.sortEntries(list, 'path');
  assert.notEqual(byPath, list);
  byPath.reverse();
  assert.deepEqual(list.map((e) => e.path), origPaths, 'path sort returns a shallow copy');

  const byProto = M.sortEntries(list, 'toString');
  assert.notEqual(byProto, list);
  assert.deepEqual(byProto.map((e) => e.path), origPaths, 'prototype key falls back to copy');

  assert.deepEqual(M.sortEntries(list, 'size').map((e) => e.branch), ['big', 'zero', 'z', 'undef']);
  assert.deepEqual(M.sortEntries(list, 'recent').map((e) => e.branch), ['big', 'zero', 'z', 'undef']);
  assert.deepEqual(M.sortEntries(list, 'oldest').map((e) => e.branch), ['zero', 'big', 'z', 'undef']);
  assert.deepEqual(list.map((e) => e.path), origPaths, 'caller entries array order stays intact');

  // NaN sizeBytes keeps original tie-break order.
  const nanList = [
    entry({ path: '/n1', branch: 'n1', sizeBytes: Number.NaN }),
    entry({ path: '/n2', branch: 'n2', sizeBytes: Number.NaN }),
  ];
  assert.deepEqual(M.sortEntries(nanList, 'size').map((e) => e.branch), ['n1', 'n2']);
});

test('WPBV-06: O(1) indexPrecheck matches PM.mergeBadge and PM.sameFileHints at 400 worktrees x 100 sameFiles', () => {
  const src = fs.readFileSync(new URL('../../js/worktrees.js', import.meta.url), 'utf8');
  const start = src.indexOf('export function indexPrecheck(');
  const end = src.indexOf('\nfunction projectOptions(', start);
  assert.ok(start >= 0 && end > start);
  const ctx = vm.createContext({ PM });
  const indexPrecheck = vm.runInContext(`(${src.slice(start, end).replace('export ', '')})`, ctx);

  const worktrees = Array.from({ length: 400 }, (_, i) => entry({ path: `/repo/wt-${i}`, branch: `b-${i}` }));
  const precheck = {
    supported: true,
    merges: worktrees.slice(0, 350).map((w, i) => (
      i % 10 === 0 ? { path: w.path, error: 'git failed' }
        : i % 7 === 0 ? { path: w.path, supported: false }
          : i % 3 === 0 ? { path: w.path, supported: true, clean: false, base: 'main', conflicts: ['a.go', 'b.go'] }
            : { path: w.path, supported: true, clean: true, base: 'main' }
    )),
    sameFiles: Array.from({ length: 100 }, (_, i) => ({
      path: `src/shared_${i}.go`,
      worktrees: [`/repo/wt-${i}`, `/repo/wt-${i + 1}`, `/repo/wt-${i}`, `/repo/wt-${(i * 3) % 400}`],
    })),
  };

  const t0 = performance.now();
  const { mergeByPath, sameFilesByPath } = indexPrecheck(precheck);
  const indexMs = performance.now() - t0;
  assert.ok(indexMs < 50, `indexPrecheck should build quickly, got ${indexMs.toFixed(2)}ms`);

  // Verify exact parity on a representative sample (and all conflict/error/missing/sameFile rows).
  const plain = (v) => JSON.parse(JSON.stringify(v));
  for (const idx of [0, 1, 2, 3, 7, 10, 14, 21, 99, 100, 299, 349, 350, 399]) {
    const w = worktrees[idx];
    assert.deepEqual(plain(mergeByPath.get(w.path) || null), PM.mergeBadge(w, precheck), `mergeBadge parity for wt-${idx}`);
    assert.deepEqual(plain(sameFilesByPath.get(w.path) || []), PM.sameFileHints(w.path, precheck), `sameFileHints parity for wt-${idx}`);
  }
});

test('WPBV-06: worktrees.js uses memoChildren for row cells and avoids duplicate M.counts() in paint()', () => {
  const src = fs.readFileSync(new URL('../../js/worktrees.js', import.meta.url), 'utf8');
  const paintSrc = src.slice(src.indexOf('  function paint() {'), src.indexOf('  function paintExternal() {'));
  assert.doesNotMatch(paintSrc, /M\.summaryText\(/, 'paint() reuses precomputed counts instead of calling M.counts() twice');
  assert.match(src, /memoChildren\(tr,\s*existingRows\?\.get\(rowKey\),\s*sig,/);
  assert.match(src, /state\.precheckRev/);
});

test('removalPlan preserves malformed keepReasons protection parity, group ordering and gitReasons isolation', () => {
  const malformed = entry({
    safe: false, gitSafe: true,
    keepReasons: [null, { kind: 'editor' }, { kind: 'review', label: 123 }],
  });
  const mPlan = M.removalPlan(malformed);
  assert.equal(mPlan.protected, true, 'protected tracks raw keepReasons presence');
  assert.deepEqual(mPlan.keepReasons, []);
  assert.deepEqual(mPlan.groups, []);

  const multi = entry({
    safe: false, gitSafe: false, tracked: 1,
    keepReasons: [
      { kind: 'context', label: 'ctx-1', items: [{ label: 'c1' }] },
      null,
      { kind: 'link', label: 'link-1', items: [{ label: 'l1' }] },
      { kind: 'link', label: 'link-2', items: [{ label: 'l2' }, { label: 'l3' }] },
      { kind: 'editor', label: 'ed-1', items: 'not-array' },
      { kind: 'unknown-kind', label: 'extra-reason' },
    ],
    occupants: [null, { pid: 'bad' }, { pid: 99, command: 'vim', host: 'terminal' }],
  });
  const plan = M.removalPlan(multi);
  assert.equal(plan.protected, true);
  assert.equal(plan.force, true);
  assert.deepEqual(plan.gitReasons, ['1 个已跟踪改动']);
  assert.deepEqual(plan.reasons, ['1 个已跟踪改动', 'ctx-1', 'link-1', 'link-2', 'ed-1', 'extra-reason']);
  assert.notEqual(plan.reasons, plan.gitReasons);
  assert.deepEqual(plan.groups.map((g) => g.kind), ['git', 'process', 'editor', 'link', 'context']);
  const linkGroup = plan.groups.find((g) => g.kind === 'link');
  assert.deepEqual(linkGroup.reasons, ['link-1', 'link-2']);
  assert.deepEqual(linkGroup.items, [{ label: 'l1' }, { label: 'l2' }, { label: 'l3' }]);
  assert.equal(M.hasOccupants(multi), true);
  assert.deepEqual(M.occupantsOf(multi).map((o) => o.pid), [99]);
  assert.deepEqual(M.agentOccupants(multi), []);
  assert.deepEqual(M.otherOccupants(multi).map((o) => o.pid), [99]);
});
