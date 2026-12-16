import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile, writeFile } from 'node:fs/promises';
import { teamFixture, settle, deferred, sampleMembers } from '../team-workspace-fixture.mjs';

const metadata = process.env.ARGO_MEMBER_DIFF_FIXTURE
  ? JSON.parse(await readFile(process.env.ARGO_MEMBER_DIFF_FIXTURE, 'utf8'))
  : { repo: '/fixture/main', path: '/fixture/worktree', base: 'origin/master', base_commit: 'a'.repeat(40), branch: 'fixture-branch' };
const worktree = { repo: metadata.repo, path: metadata.path, base: metadata.base, baseCommit: metadata.base_commit, branch: metadata.branch };
async function fixture(w = worktree, editor = true, report) {
  const member = sampleMembers(1, 0)[0];
  member.task.worktree = w;
  if (report) member.task.report = report;
  const f = await teamFixture({ members: [member], editor });
  f.app.ws.roots = [{ path: metadata.repo }];
  const p = f.createPane({ memberId: member.id }); await settle(); await settle();
  const button = p.body.querySelectorAll('button').find((el) => el.textContent === '查看登记工作树改动');
  return { ...f, p, button, open: () => f.dispatch(button, 'click') };
}
const reviewCalls = (f) => f.calls.filter((c) => c[0] === 'openReview');

test('real member onclick sends branch on the task worktree, including uncommitted files', async () => {
  const f = await fixture();
  assert.match(f.button.title, /登记工作树当前相对基线的差量/);
  assert.doesNotMatch(f.button.title, /全部改动/);
  await f.open();
  const [action] = reviewCalls(f);
  assert.deepEqual(JSON.parse(JSON.stringify(action)), ['openReview', 'fixture', 'fixture-ws', 'root:/fixture', {
    mode: 'branch', repo: metadata.path, base: metadata.base_commit,
  }]);
  assert.deepEqual(f.calls.find((c) => c[0] === 'stat'), ['stat', 'fixture', 'fixture-ws', metadata.path]);
  assert.equal(f.app.ui.ctx, 'root:/fixture');
  if (process.env.ARGO_MEMBER_DIFF_EVIDENCE) await writeFile(process.env.ARGO_MEMBER_DIFF_EVIDENCE, JSON.stringify({
    host: action[1], workspace: action[2], context: action[3], scope: action[4], expected_files: metadata.untracked || [],
  }, null, 2) + '\n');
  f.p.dispose();
});

test('member source mismatch names both sources and keeps the registered worktree review scope', async () => {
  const commit = 'b'.repeat(40);
  const source = { kind: 'registered_worktree', status: 'mismatch', head: 'c'.repeat(40), base_commit: metadata.base_commit,
    message: '来源不一致（source mismatch）：report 引用的部分提交不在登记分支历史中；下方展示登记工作树差量。',
    report_commits: [{ commit, relation: 'outside_branch', message: '不在登记分支历史中；用途未知（交付或证据）' }] };
  const f = await fixture({ ...worktree, source }, true, { status: 'done', summary: 'nested /untrusted/path delivery', commits: [commit] });
  const block = f.p.body.querySelector('.tc-diff-source');
  assert.equal(block.getAttribute('data-source-status'), 'mismatch');
  for (const text of [metadata.path, metadata.branch, metadata.repo, source.head, commit, 'source mismatch', '用途未知', '交付覆盖未知', 'argo review --repo']) {
    assert.ok(block.textContent.includes(text), text);
  }
  await f.open();
  const scope = reviewCalls(f)[0][4];
  assert.equal(scope.repo, metadata.path);
  assert.equal(Object.hasOwn(scope, 'head'), false, 'report must never choose a review head');
  assert.equal(scope.base, metadata.base_commit);
  f.p.dispose();
});

test('unknown, absent, and already merged report sources never claim delivery coverage', async () => {
  for (const source of [undefined,
    { status: 'unknown', message: '部分报告提交来源未知。', report_commits: [{ commit: 'deadbeef', relation: 'unknown', message: '来源未知：登记仓库无法解析此 commit ID' }] },
    { status: 'match', message: 'report 引用的提交均在登记分支历史中。', report_commits: [{ commit: 'abcd1234', relation: 'in_base', message: '已在基线历史中，不属于本次新增提交' }] },
  ]) {
    const f = await fixture({ ...worktree, source }, true, { commits: ['<b>evidence</b>'], summary: 'evidence' });
    const block = f.p.body.querySelector('.tc-diff-source');
    assert.equal(block.getAttribute('data-source-status'), source?.status || 'unknown');
    assert.match(block.textContent, /交付覆盖未知/);
    assert.doesNotMatch(block.textContent, /source mismatch/);
    assert.equal(block.querySelector('b'), null, 'report entries remain inert text');
    if (source?.report_commits?.length) assert.ok(block.textContent.includes(source.report_commits[0].message));
    else assert.match(block.textContent, /来源尚未核验/);
    f.p.dispose();
  }
});

test('adopted worktree uses its recorded base when baseCommit is empty', async () => {
  const f = await fixture({ ...worktree, baseCommit: '' }); await f.open();
  const scope = reviewCalls(f)[0][4];
  assert.equal(scope.base, metadata.base); assert.equal(scope.mode, 'branch');
  assert.equal(scope.repo, metadata.path); assert.equal(Object.hasOwn(scope, 'head'), false);
  f.p.dispose();
});

test('removed or invalid worktree is explicitly unavailable and never falls back to refs', async () => {
  for (const response of [null, { dir: false }, Object.assign(new Error('not found'), { status: 404 })]) {
    const f = await fixture();
    f.state.stat = async () => { if (response instanceof Error) throw response; return response; };
    await f.open();
    assert.equal(reviewCalls(f).length, 0);
    assert.match(f.calls.find((c) => c[0] === 'toast')?.[1] || '', /工作树已不存在/);
    f.p.dispose();
  }
});

test('missing path or denied workspace stat never open another comparison', async () => {
  const noPath = await fixture({ ...worktree, path: '' }); await noPath.open();
  assert.equal(noPath.calls.some((c) => c[0] === 'stat' || c[0] === 'openReview'), false);
  assert.match(noPath.calls.find((c) => c[0] === 'toast')[1], /没有工作树路径/); noPath.p.dispose();
  const denied = await fixture(); denied.app.ws.roots = [{ path: '/another-workspace' }];
  denied.state.stat = async () => { throw Object.assign(new Error('拒绝访问'), { status: 403 }); };
  await denied.open();
  assert.equal(reviewCalls(denied).length, 0);
  assert.match(denied.calls.find((c) => c[0] === 'toastError')[2], /拒绝访问/); denied.p.dispose();
});

test('host, workspace or editor permission changes during stat cannot redirect the member action', async () => {
  for (const change of ['host', 'workspace', 'permission']) {
    const f = await fixture(), pending = deferred(); f.state.stat = () => pending.promise;
    const opening = f.open();
    if (change === 'host') f.state.hostID = 'other-host';
    else if (change === 'workspace') f.app.wsId = 'other-ws';
    else f.state.editor = false;
    pending.resolve({ dir: true }); await opening;
    assert.equal(reviewCalls(f).length, 0, change);
    assert.deepEqual(f.calls.find((c) => c[0] === 'stat').slice(1, 3), ['fixture', 'fixture-ws']);
    f.p.dispose();
  }
});

test('a workspace switch while review.js loads cannot deliver to the new workspace', async () => {
  const f = await fixture(), pending = deferred(); f.state.reviewImport = pending;
  const opening = f.open(); await settle();
  f.app.wsId = 'other-ws'; pending.resolve(); await opening;
  assert.equal(reviewCalls(f).length, 0); f.p.dispose();
});

for (const phase of ['stat', 'import']) test(`navigation A → B → A retires a member click while ${phase} awaits`, async () => {
  const f = await fixture(), pending = deferred();
  if (phase === 'stat') f.state.stat = () => pending.promise;
  else f.state.reviewImport = pending;
  const oldIntent = f.navigation.beginNavigation();
  const opening = f.open(); await settle();
  f.app.wsId = 'other-ws'; f.navigation.beginNavigation();
  f.app.wsId = 'fixture-ws'; f.navigation.beginNavigation();
  assert.equal(oldIntent(), false, 'production navigation.js retires the original generation');
  pending.resolve({ dir: true }); await opening;
  assert.equal(reviewCalls(f).length, 0, 'returning to equal host/ws must not revive the old click');
  await f.open();
  assert.equal(reviewCalls(f).length, 1, 'a fresh member click still opens the comparison');
  f.p.dispose();
});

test('editor capability is required both for the button and a retained click handler', async () => {
  const f = await fixture(worktree, false); assert.equal(f.button, undefined); f.p.dispose();
  const retained = await fixture(); retained.state.editor = false; await retained.open();
  assert.equal(retained.calls.some((c) => c[0] === 'stat' || c[0] === 'openReview'), false); retained.p.dispose();
});
