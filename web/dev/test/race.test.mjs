// Same-task race model (docs/api.md v1.36). node --test web/dev/test/*.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import * as R from '../../js/race-model.js';

const member = (over = {}) => ({
  name: 'dscc', cli: 'DeepSeek CC', task: 't1', branch: 'race/x/dscc', path: '/w/dscc', state: 'done', outcome: 'reported_done',
  durationSec: 65, commits: 2, committed: { files: 2, added: 10, deleted: 1 }, uncommitted: { files: 0, added: 0, deleted: 0 },
  total: { files: 2, added: 10, deleted: 1 }, check: { state: 'passed' }, summary: '完成', worktreeRemoved: false, winner: false, ...over,
});
const view = (over = {}) => ({ id: 'x', repo: '/r', base: 'main', baseCommit: 'abc1234567', settled: true, winner: '', members: [member(), member({ name: 'codex', branch: 'race/x/codex', path: '/w/codex', uncommitted: { files: 1, added: 3, deleted: 0 } })], ...over });

test('duration and change text', () => {
  assert.equal(R.durationText(42), '42s');
  assert.equal(R.durationText(65), '1m05s');
  assert.equal(R.durationText(3720), '1h02m');
  assert.equal(R.durationText(undefined), '—');
  assert.equal(R.changeText({ added: 120, deleted: 8 }), '+120 −8');
  assert.equal(R.changeText(undefined), '+0 −0');
});

test('state column keeps the process state apart from the worker outcome', () => {
  assert.equal(R.stateText(member()), '已完成 · 汇报完成');
  assert.equal(R.stateText(member({ state: 'running', outcome: 'running' })), '运行中');
  assert.equal(R.stateText(member({ state: 'failed', outcome: 'failed' })), '失败');
  assert.equal(R.stateTone(member()), 'ok');
  assert.equal(R.stateTone(member({ state: 'running', outcome: 'running' })), 'active');
  assert.equal(R.stateTone(member({ state: 'done', outcome: 'partial' })), 'warn');
  assert.equal(R.stateTone(member({ state: 'failed', outcome: 'failed' })), 'bad');
});

test('check column wording: not set, checking, passed, failed with the exit code', () => {
  assert.equal(R.checkInfo({ state: 'none' }).text, '未设置检查');
  assert.equal(R.checkInfo({ state: 'checking' }).text, '检查中');
  assert.equal(R.checkInfo({ state: 'checking', queue: '等复核名额（已运行 2/2）' }).text, '排队中');
  assert.match(R.checkTitle({ state: 'checking', queue: '等复核名额（已运行 2/2）' }), /排队：等复核名额/);
  assert.equal(R.checkInfo({ state: 'waiting' }).text, '等待完成');
  assert.deepEqual(R.checkInfo({ state: 'passed' }), { text: '通过', tone: 'ok' });
  assert.deepEqual(R.checkInfo({ state: 'failed', exitCode: 2 }), { text: '失败 exit 2', tone: 'bad' });
  assert.equal(R.checkInfo({ state: 'timeout' }).tone, 'bad');
  assert.equal(R.checkInfo({ state: 'skipped' }).text, '未运行');
  assert.equal(R.checkInfo({ state: 'error' }).text, '出错');
  assert.match(R.checkTitle({ state: 'failed', command: 'make test', log: '/l/check.log', tail: ['a', 'b'], durationMs: 1500 }), /命令：make test[\s\S]*1\.5s[\s\S]*日志：\/l\/check\.log[\s\S]*a\nb/);
});

test('a race can be picked once, after everyone is settled', () => {
  assert.equal(R.pickBlocker(view()), '');
  assert.match(R.pickBlocker(view({ settled: false })), /结束/);
  assert.match(R.pickBlocker(view({ winner: 'dscc' })), /已选择 dscc/);
  assert.ok(R.pickBlocker(null));
});

test('pick plan lists exactly the worktrees that will be removed', () => {
  const v = view({ members: [member(), member({ name: 'codex', path: '/w/codex', branch: 'race/x/codex', uncommitted: { files: 1, added: 3, deleted: 0 } }), member({ name: 'gone', path: '/w/gone', branch: 'race/x/gone', worktreeRemoved: true })] });
  const plan = R.pickPlan(v, 'dscc');
  assert.deepEqual(plan.remove, [{ name: 'codex', path: '/w/codex', dirty: true }]);
  assert.deepEqual(plan.keep, ['race/x/dscc', 'race/x/codex', 'race/x/gone']);
  assert.equal(plan.base, 'main');
  assert.equal(plan.winnerDirty, false);
  assert.equal(R.pickPlan(v, 'codex').winnerDirty, true);
  assert.throws(() => R.pickPlan(v, 'nobody'), /没有成员/);
});

test('an ignored-files refusal is recognised by code, not by its text', () => {
  const worktrees = [
    { member: 'codex', task: 't2', path: '/w/codex', ignored: 2, ignoredSample: ['.env.local', 'node_modules/'] },
    { member: 'cd', task: 't3', path: '/w/cd', ignored: 8, ignoredSample: ['cache-1', 'cache-2', 'cache-3', 'cache-4', 'cache-5'] },
  ];
  const err = { status: 409, message: '不能选 dscc…', body: { error: '不能选 dscc…', code: 'ignored_files', worktrees } };
  assert.deepEqual(R.ignoredRefusal(err), worktrees);
  assert.equal(R.ignoredRefusal({ status: 409, body: { error: '败者工作树不能删除' } }), null);
  assert.equal(R.ignoredRefusal({ status: 400, body: { code: 'ignored_files', worktrees } }), null);
  assert.equal(R.ignoredRefusal({ status: 409, body: { code: 'ignored_files', worktrees: [] } }), null);
  assert.equal(R.ignoredRefusal(null), null);
  // The confirm line is exactly the worktree manager's wording.
  assert.equal(R.ignoredLine(worktrees[0]), '败者工作树 codex 包含 2 个被 .gitignore 忽略的文件（如 .env.local、node_modules/），删除后无法恢复');
  assert.equal(R.ignoredLine(worktrees[1]), '败者工作树 cd 包含 8 个被 .gitignore 忽略的文件（如 cache-1、cache-2、cache-3、cache-4、cache-5…），删除后无法恢复');
  // Cancelling leaves everything as it was.
  assert.match(R.ignoredCancelNote(view({ winner: 'dscc' })), /已选定的赢家 dscc 不受影响/);
  assert.match(R.ignoredCancelNote(view()), /没有记录胜者/);
});

test('start body: repo, prompt and at least two distinct CLIs', () => {
  const ok = { workspace: 'w', repo: '/r', prompt: ' 实现导出 ', clis: ['dscc', 'codex', 'dscc'], name: 'race-1', check: ' go test ./... ' };
  assert.deepEqual(R.startBody(ok), { workspace: 'w', repo: '/r', name: 'race-1', prompt: '实现导出', clis: ['dscc', 'codex'], autonomy: 'full', check: 'go test ./...' });
  assert.equal(R.startBody({ ...ok, check: '  ' }).check, undefined);
  assert.equal(R.startBody({ ...ok, run: 'run-1' }).run, 'run-1');
  assert.equal(R.DEFAULT_AUTONOMY, 'full');
  assert.throws(() => R.startBody({ ...ok, repo: '' }), /仓库/);
  assert.throws(() => R.startBody({ ...ok, prompt: ' ' }), /提示词/);
  assert.throws(() => R.startBody({ ...ok, clis: ['dscc'] }), /至少选 2/);
  assert.throws(() => R.startBody({ ...ok, clis: ['dscc', 'dscc'] }), /至少选 2/);
  assert.throws(() => R.startBody({ ...ok, autonomy: 'root' }), /权限/);
});

test('start body FT56-01: N copies of one role, and an optional base', () => {
  const ok = { workspace: 'w', repo: '/r', prompt: '实现导出', name: 'race-1', mode: 'role', role: 'coder', count: '3', clis: ['dscc', 'codex'] };
  assert.deepEqual(R.startBody(ok), { workspace: 'w', repo: '/r', name: 'race-1', prompt: '实现导出', role: 'coder', count: 3, autonomy: 'full' });
  assert.equal(R.startBody({ ...ok, base: ' integrate/argo-next ' }).base, 'integrate/argo-next');
  assert.equal(R.startBody({ ...ok, mode: 'clis', base: ' ' }).base, undefined);
  for (const [bad, re] of [[{ role: '' }, /角色/], [{ count: '1' }, /2–5/], [{ count: '6' }, /2–5/], [{ count: '2.5' }, /2–5/], [{ base: '-x' }, /基线/]]) {
    assert.throws(() => R.startBody({ ...ok, ...bad }), re, JSON.stringify(bad));
  }
  assert.deepEqual(R.raceRoles([{ name: 'coder', engine: 'claude', available: true }, { name: 'sh', engine: 'other', available: true }]).map((r) => r.name), ['coder']);
});

test('pair FT56-02: at most two ticks, refs between their branches in table order', () => {
  const view = { repo: '/r', members: [{ name: 'a', branch: 'race/x/a' }, { name: 'b', branch: 'race/x/b' }, { name: 'c', branch: 'race/x/c' }] };
  let p = R.pairToggle([], 'c', true, view);
  assert.equal(R.pairReview(view, p), null); // one tick: no pair
  p = R.pairToggle(p, 'a', true, view);
  assert.deepEqual(R.pairReview(view, p), { mode: 'refs', repo: '/r', base: 'race/x/a', head: 'race/x/c' });
  p = R.pairToggle(p, 'b', true, view); // a third tick drops the oldest (c)
  assert.deepEqual(p, ['a', 'b']);
  assert.deepEqual(R.pairToggle(p, 'a', false, view), ['b']);
  assert.deepEqual(R.pairToggle(['a', 'gone'], '', false, view), ['a']); // a member no longer listed
});

test('race name is a branch-safe local timestamp', () => {
  assert.equal(R.raceName(new Date(2026, 10, 2, 9, 5, 7)), 'race-1102-090507');
});

test('only installed Claude/Codex profiles can race', () => {
  const list = [
    { name: 'a', engine: 'claude', available: true }, { name: 'b', engine: 'codex' }, { name: 'c', engine: 'other' },
    { name: 'd', engine: 'claude', available: false },
  ];
  assert.deepEqual(R.raceCandidates(list).map((p) => p.name), ['a', 'b']);
});

test('race members are kept together at the first member; the leader stays first', () => {
  const rec = (id, race) => ({ id, task: race ? { race: { id: race, member: id } } : undefined });
  const records = [rec('lead'), rec('a1', 'r1'), rec('solo'), rec('a2', 'r1'), rec('b1', 'r2'), rec('b2', 'r2')];
  assert.deepEqual(R.groupRaceMembers(records).map((r) => r.id), ['lead', 'a1', 'a2', 'solo', 'b1', 'b2']);
  // A leader record that happens to be a race member is never moved.
  const odd = [rec('x', 'r1'), rec('y', 'r1')];
  assert.deepEqual(R.groupRaceMembers(odd).map((r) => r.id), ['x', 'y']);
  assert.equal(R.raceGroupOf(records, records[0]), null);
  assert.deepEqual(R.raceGroupOf(records, records[1]), { key: 'race:r1', id: 'r1', label: '同题对比 r1', count: 2 });
});

test('a stale pick is reported instead of becoming an unhandled rejection', async () => {
  const stale = view({ members: [member()] });
  // The confirmation dialog throws when the member left the view (pickPlan).
  const failed = await R.pickSafely(async () => { throw new Error('没有成员 gone'); }, stale, 'gone');
  assert.deepEqual(failed, { done: false, error: '没有成员 gone' });
  const rejected = await R.pickSafely(async () => { throw new Error('网络错误'); }, stale, 'dscc');
  assert.deepEqual(rejected, { done: false, error: '网络错误' });
  // A user cancel is not an error; a successful pick returns done:true.
  assert.deepEqual(await R.pickSafely(async () => null, stale, 'dscc'), { done: false, error: '' });
  assert.deepEqual(await R.pickSafely(async () => true, stale, 'dscc'), { done: true, error: '' });
});

test('BG192-01: a cancelled check reads as cancelled', () => {
  assert.equal(R.checkInfo({ state: 'cancelled' }).text, '已取消');
});

test('usage cell FT56-04: tokens without cache reads, cost when priced, details in the title', () => {
  const u = { input: 12000, output: 3000, cacheRead: 900000, cacheWrite: 5000, requests: 40, total: 920000, cost: 0.84, currency: 'USD' };
  const c = R.usageCell(u);
  assert.equal(c.text, '2万 · $0.840');
  assert.match(c.title, /未缓存输入 1.2万 · 输出 3000 · 缓存读 90万 · 缓存写 5000/);
  assert.match(c.title, /含缓存读共 92万 · 40 次请求/);
  for (const [v, text, title] of [
    [{ ...u, cost: undefined, currency: undefined }, '2万', /价格表里没有这些模型/],
    [{ ...u, costPartial: true, unpriced: ['kimi-k2'] }, '2万 · $0.840+', /部分模型未定价：kimi-k2/],
    [{ ...u, error: 'line 9: bad' }, '2万 · $0.840', /有一部分没读出来：line 9: bad/],
    [null, '—', /还没有会话记录/],
  ]) {
    const got = R.usageCell(v);
    assert.equal(got.text, text);
    assert.match(got.title, title);
  }
});

test('share FT56-05: targets, default to the winner, and what the preview says', () => {
  const view = { winner: 'd', members: [{ name: 'a', state: 'done' }, { name: 'b', state: 'done' }, { name: 'c', state: 'running' }, { name: 'd', state: 'done' }] };
  const t = R.shareTargets(view, 'a');
  assert.deepEqual(t.list.map((x) => [x.name, x.why]), [['b', ''], ['c', '还在运行，结束后才能发给它'], ['d', '']]);
  assert.equal(t.selected, 'd', '已选胜者时默认发给胜者，不是第一个');
  assert.equal(R.shareTargets({ ...view, winner: '' }, 'c').selected, 'a', '没选胜者时取第一个已结束的成员');
  assert.equal(R.shareTargets({ ...view, winner: 'a' }, 'a').selected, 'b', '从胜者自己发出时不默认发给自己');
  assert.equal(R.shareTargets({ members: [{ name: 'a' }, { name: 'c', state: 'running' }] }, 'a').selected, '');
  for (const [p, re] of [
    [{ files: ['x_test.go', 'y_test.go'], bytes: 2100, full: true }, /2 个文件，diff 2.1 KiB，原样附上/],
    [{ files: ['a.go'], bytes: 200000, full: false }, /1 个文件，diff 195 KiB，太大：只发分支名、文件列表和查看命令/],
    [{ files: [], bytes: 0, full: false }, /这个范围里它没有改动/],
  ]) assert.match(R.sharePreviewText(p), re);
});
