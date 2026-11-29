// New-task flow (WF-01/02/03): base progress rows, the bases sent to loomd,
// and each Agent's first message.
import test from 'node:test';
import assert from 'node:assert/strict';
import { baseRow, chosenBases, fastForwardLine, taskAgentPrompt, launchProfiles, taskLaunches, roleOption, ROLE_PICK, SKIP_PICK } from '../../js/taskflow-model.js';

test('progress rows say what each repo starts from', () => {
  assert.deepEqual(baseRow(undefined), { state: 'pending', text: '正在获取 origin 的默认分支…' });
  assert.deepEqual(baseRow({ base: 'origin/master', fetched: true }), { state: 'ok', text: 'origin/master（已获取）' });
  assert.deepEqual(baseRow({ base: 'feat', existing: true }), { state: 'ok', text: '已有分支 feat，直接检出' });
  assert.deepEqual(baseRow({ base: 'main', noRemote: true }), { state: 'local', text: '没有 origin 远端，用本地 main' });
  // git's own words, unchanged (credentials, proxy)
  const msg = "git fetch origin master 失败：fatal: unable to access 'https://x/': Proxy CONNECT aborted";
  assert.deepEqual(baseRow({ error: msg, local: 'master' }), { state: 'error', text: '获取失败：' + msg });
  assert.deepEqual(baseRow({ error: msg, local: 'dev', useLocal: true }), { state: 'local', text: '用本地 dev 继续' });
});

test('a failed fetch blocks creation until the user picks the local branch', () => {
  const r = new Map([
    ['/a', { base: 'origin/master', fetched: true }],
    ['/b', { error: 'timeout', local: 'dev' }],
    ['/c', { base: 'main', noRemote: true }],
    ['/d', { base: 't1', existing: true }],
  ]);
  assert.deepEqual(chosenBases(['/a', '/b', '/c', '/d'], r), { bases: { '/a': 'origin/master' }, failed: ['/b'] });
  r.get('/b').useLocal = true;
  assert.deepEqual(chosenBases(['/a', '/b', '/c', '/d'], r), { bases: { '/a': 'origin/master', '/b': 'dev' }, failed: [] });
  // no answer yet is not a base
  assert.deepEqual(chosenBases(['/e'], r), { bases: {}, failed: ['/e'] });
});

test('the create toast adds one line about the local default branch', () => {
  const moved = { fastForward: { updated: true, branch: 'master', text: '本地 master 已快进到 origin/master（11111111 → 22222222）' } };
  const skipped = { fastForward: { updated: false, branch: 'master', reason: '本地 master 有 2 个未推送提交，未快进', text: '本地 master 有 2 个未推送提交，未快进' } };
  // One repository: the line alone, exactly the server's words.
  assert.equal(fastForwardLine(new Map([['/a', moved]]), ['/a']), moved.fastForward.text);
  assert.equal(fastForwardLine(new Map([['/a', skipped]]), ['/a']), skipped.fastForward.text);
  // Several repositories: each line names its repository.
  const all = new Map([['/a', moved], ['/b', skipped], ['/c', { base: 'origin/trunk', fetched: true }]]);
  assert.equal(fastForwardLine(all, ['/a', '/b', '/c'], (p) => p.slice(1)), 'a：' + moved.fastForward.text + '；b：' + skipped.fastForward.text);
  // Nothing was attempted (switch off, a typed base, no fetch): say nothing.
  assert.equal(fastForwardLine(new Map([['/c', { base: 'origin/trunk', fetched: true }]]), ['/c']), '');
  assert.equal(fastForwardLine(null, ['/a']), '');
});

test('each Agent hears the task, its own repo and its siblings', () => {
  const repos = [{ name: 'a', path: '/w/a/worktrees/t' }, { name: 'b', path: '/w/b/worktrees/t' }, { name: 'c', path: '/w/c/worktrees/t' }];
  const p = taskAgentPrompt({ task: 't', repos, self: repos[1].path, text: '  加一个字段\n' });
  assert.equal(p, [
    '本需求是任务「t」，涉及 3 个仓库，每个仓库一个 Agent。你负责 /w/b/worktrees/t。',
    '其他仓库的 worktree（只读参考，不要修改，由各自的 Agent 负责）：',
    '- a: /w/a/worktrees/t',
    '- c: /w/c/worktrees/t',
    '',
    '需求：',
    '加一个字段',
  ].join('\n'));
  assert.ok(!p.includes('- b:'), 'its own repo is not a sibling');
  // siblings only
  assert.ok(taskAgentPrompt({ task: 't', repos, self: repos[0].path, text: '' }).endsWith('- c: /w/c/worktrees/t'));
  // one repo: the request as typed, or nothing (the Agent starts as from ＋)
  assert.equal(taskAgentPrompt({ task: 't', repos: [repos[0]], self: repos[0].path, text: 'x' }), 'x');
  assert.equal(taskAgentPrompt({ task: 't', repos: [repos[0]], self: repos[0].path, text: ' ' }), '');
});

// FT117-01
import { taskBrief, briefPrompt, BRIEF_WAIT } from '../../js/taskflow-model.js';

test('an Agent started later in a task gets the same brief, waiting for the ask', () => {
  const wt = (repo) => `/w/${repo}/worktrees/t`;
  const ws = (roots, requirement) => ({
    roots: [...roots.map((r) => ({ path: wt(r), name: `${r} · t`, worktree: 't' })), { path: '/w/main', name: 'main' }],
    tasks: [{ name: 't', roots: roots.map(wt), ...(requirement ? { requirement } : {}) }],
  });
  const req = { text: '跳过时长改成按素材配置' };
  const cases = [
    // [ws, cwd, sub or null]
    [ws(['a', 'b', 'c'], req), '/w/main', null], // not a task worktree
    [ws(['a'], null), wt('a'), null], // nothing to tell
    [ws(['a'], req), wt('a'), '需求'],
    [ws(['a', 'b', 'c'], null), wt('b'), '另外 2 个仓库的路径'],
    [ws(['a', 'b', 'c'], req), wt('b'), '需求 + 另外 2 个仓库的路径'],
    [ws(['a', 'b', 'c'], req), wt('b') + '/src', '需求 + 另外 2 个仓库的路径'], // an Agent that moved inside its worktree
    [ws(['a', 'b', 'c'], req), wt('b') + '-old', null], // a sibling directory with the same prefix
  ];
  for (const [w, cwd, sub] of cases) assert.equal(taskBrief(w, cwd)?.sub ?? null, sub, `${cwd} ${w.tasks[0].roots.length}`);
  const b = taskBrief(ws(['a', 'b', 'c'], req), wt('b'));
  // The task's own Agents' text with the repo names, then a line not to start on it.
  assert.equal(briefPrompt(b), taskAgentPrompt({ task: 't', repos: ['a', 'b', 'c'].map((r) => ({ name: r, path: wt(r) })), self: wt('b'), requirement: req }) + '\n\n' + BRIEF_WAIT);
  // A quick command's own prompt is the request: no waiting line.
  const q = briefPrompt(b, '把 ad_style 那部分做完');
  assert.ok(q.includes('需求：\n跳过时长改成按素材配置\n\n把 ad_style 那部分做完') && !q.includes(BRIEF_WAIT), q);
  assert.equal(briefPrompt(null, 'x'), 'x');
});

// FT39-01
import { parseRequirement, requirementText, requirementLine } from '../../js/taskflow-model.js';

test('the requirement field: a lone link, text with a link, plain text', () => {
  const cases = [
    ['', null],
    ['  https://examplecorp.docs.example.com/docx/abc?x=1  ', { url: 'https://examplecorp.docs.example.com/docx/abc?x=1' }],
    ['endcard 跳过时长，见 https://tracker.example/story/9）', { text: 'endcard 跳过时长，见 https://tracker.example/story/9）', url: 'https://tracker.example/story/9' }],
    ['加 currency 字段', { text: '加 currency 字段' }],
    ['javascript:alert(1)', { text: 'javascript:alert(1)' }],
  ];
  for (const [raw, want] of cases) assert.deepEqual(parseRequirement(raw), want, raw);
  assert.equal(requirementText({ text: '见 https://x.example/a', url: 'https://x.example/a' }), '见 https://x.example/a', 'the link is not repeated');
  assert.equal(requirementText({ text: '改样式', url: 'https://x.example/a' }), '改样式\nhttps://x.example/a');
  assert.equal(requirementLine({ text: '第一行\n第二行'.repeat(30) }, 10), '第一行 第二行第一…');
  assert.equal(requirementLine(null), '');
});

test('the first message carries the task requirement before the Agent note', () => {
  const repos = [{ name: 'a', path: '/w/a' }, { name: 'b', path: '/w/b' }];
  const msg = taskAgentPrompt({ task: 't', repos, self: '/w/a', text: '先看接口', requirement: { url: 'https://prd.example/1' } });
  assert.match(msg, /需求：\nhttps:\/\/prd\.example\/1\n\n先看接口$/);
  assert.equal(taskAgentPrompt({ task: 't', repos: [repos[0]], self: '/w/a', requirement: { text: '只有需求' } }), '只有需求');
});

// FT43-02
import { rememberValue, recentFor } from '../../js/taskflow-model.js';

test('recent bases: per repo, newest first, no duplicates, capped; several repos share only common ones', () => {
  let m = {};
  for (const b of ['release/1.17', 'integrate/argo-next', 'release/1.18', 'integrate/argo-next', '  ', 'a', 'b', 'c']) m = rememberValue(m, ['/r/a'], b, 5);
  assert.deepEqual(m['/r/a'], ['c', 'b', 'a', 'integrate/argo-next', 'release/1.18']);
  m = rememberValue(m, ['/r/a', '/r/b'], 'feat/[x]*?', 5); // stored as typed, wildcards and all
  assert.deepEqual(recentFor(m, ['/r/a', '/r/b']), ['feat/[x]*?']);
  assert.deepEqual(recentFor(m, ['/r/b', '/r/c']), []);
  assert.deepEqual(recentFor(m, []), []);
  assert.deepEqual(recentFor({ '/r/a': 'broken' }, ['/r/a']), [], 'a damaged entry reads as empty');
});

// FT39-02
import { progressCells, progressSummary, retireRunning, progressAgentCell } from '../../js/taskflow-model.js';

test('task progress: core cells and the 还差 summary', () => {
  const c = progressCells({ count: 2, truncated: true, baseAhead: 3, unpushed: 1 });
  assert.deepEqual(c.map((x) => [x.key, x.text, x.need]), [['changes', '未提交 2+', '提交'], ['base', '领先基线 3', ''], ['push', '未推送 1', '推送']]);
  assert.equal(progressCells({ count: 0, baseAhead: -1, unpushed: 0 })[1].text, '基线未知');
  assert.deepEqual(progressCells({ count: 0, baseAhead: 0, unpushed: -1 })[2], { key: 'push', text: '没有远端', tone: 'none', need: '', title: '这个仓库没有远端分支可比' });
  const rows = [
    { name: 'a', cells: [...progressCells({ count: 0, baseAhead: 1, unpushed: 0 }), { key: 'mr', need: '' }] },
    { name: 'b', cells: progressCells({ count: 2, baseAhead: 0, unpushed: 0 }) },
    { name: 'c', cells: [...progressCells({ count: 0, baseAhead: 2, unpushed: 2 }), { key: 'scm', need: '编译' }, { key: 'mr', need: 'MR' }] },
  ];
  assert.equal(progressSummary(rows), '还差：b 提交；c 推送、编译和MR');
  assert.equal(progressSummary([rows[0]]), '各仓库都没有剩下的事');
  assert.equal(progressSummary([{ name: 'x', cells: progressCells({ error: 'git 超时' }) }]), '还差：有仓库读取失败');
});

// FT105-01: 「归入任务」 / 「移出任务」 choices for one worktree row.
test('task-of choices follow the grouping and the manual assignment', async () => {
  const { taskOfChoices } = await import('../../js/taskrules.js');
  const wt = (path, worktree) => ({ path, worktree, kind: 'worktree' });
  const ws = {
    roots: [{ path: '/r/a', kind: 'main' }, wt('/w/a1', 'sd-trace-a'), wt('/w/b1', 'sd-trace-b'), wt('/w/c1', 'other'), wt('/w/d1', 'manual')],
    tasks: [
      { name: 'sd', roots: ['/w/a1', '/w/b1', '/w/d1'] }, // branch group + d1 put in by hand
      { name: 'other', roots: ['/w/c1'] },
      { name: 'old', roots: [], retired: true },
    ],
    taskOf: { '/w/d1': 'sd' },
  };
  assert.deepEqual(taskOfChoices(ws, '/w/a1'), { current: 'sd', moveOut: 'sd-trace-a', targets: ['other'] }); // stands alone under its directory name
  assert.deepEqual(taskOfChoices(ws, '/w/d1'), { current: 'sd', moveOut: '', targets: ['other'] }); // withdraw the manual assignment
  assert.deepEqual(taskOfChoices(ws, '/w/c1'), { current: 'other', moveOut: null, targets: ['sd'] }); // already its own task
  assert.equal(taskOfChoices(ws, '/r/a'), null);
  assert.deepEqual(taskOfChoices({ ...ws, taskOf: { '/w/c1': 'other' } }, '/w/c1').moveOut, null); // moved out before
});

// FT139-01: 取消退役 names the saved commit of a missing worktree.
test('restore notice offers the saved commits', async () => {
  const { restoreNotice } = await import('../../js/taskrules.js');
  const r = (name, repoName) => ({ ref: 'refs/argo/rescue/' + name, repoName });
  assert.deepEqual(restoreNotice('t', []), { text: '已取消退役「t」', saved: [] });
  const one = restoreNotice('t', ['/w/pack'], { '/w/pack': [r('t-1', 'pack'), r('t-2', 'pack')] });
  assert.equal(one.text, '已取消退役「t」：pack 的 worktree 已不在，有一个保存的提交');
  assert.equal(one.saved[0].r.ref, 'refs/argo/rescue/t-2'); // the newest
  assert.equal(restoreNotice('t', ['/w/a', '/w/b'], { '/w/b': [r('t-3', 'b')] }).text, '已取消退役「t」：2 个仓库的 worktree 已不在，其中 1 个有保存的提交');
  assert.deepEqual(restoreNotice('t', ['/w/a'], {}), { text: '已取消退役「t」：1 个仓库的 worktree 已不在，只恢复剩下的', saved: [] });
});

test('task progress: an unread cell is its own sentence, not 还差 (FT103-01)', () => {
  const unk = (why) => ({ key: 'mr', need: 'MR', unknown: { what: 'MR', why } }); // need ignored when unknown
  const rows = [
    { name: 'a', cells: [unk('需要登录')] },
    { name: 'b', cells: [{ key: 'changes', need: '提交' }, unk('需要登录')] },
    { name: 'c', cells: [unk('')] },
  ];
  assert.equal(progressSummary(rows), '还差：b 提交。a、b 的 MR 没读到（需要登录）。c 的 MR 没读到');
  assert.equal(progressSummary([rows[0]]), 'a 的 MR 没读到（需要登录）');
  assert.equal(progressSummary([{ name: 'a', cells: [{ key: 'check', unknown: { what: '复核', why: '超时' } }] }]), 'a 的复核没读到（超时）');
});

test('task progress: a failed check is still to do (FT136-03)', () => {
  const ok = progressCells({ count: 0, baseAhead: 1, unpushed: 0 });
  assert.equal(progressSummary([{ name: 'a', cells: [...ok, { key: 'check', need: '复核' }] }]), '还差：a 复核');
  assert.equal(progressSummary([{ name: 'a', cells: [...ok, { key: 'check', need: '' }] }]), '各仓库都没有剩下的事');
});

test('retire: what still runs in the task, from page data only (FT144-01)', () => {
  const ctxs = new Set(['task:t', 'root:/w/a']);
  const cards = [
    { run: 'r1', terminal: 'x1', context: 'root:/w/a', state: 'done', title: '补测' },
    { run: 'r2', terminal: 'x2', context: 'task:t', state: 'waiting', title: '' , cli: 'claude' },
    { run: 'r3', terminal: 'x3', context: 'task:t', state: 'working', title: '改卡片' },
    { run: 'r4', terminal: 'x4', context: 'task:t', state: 'working', title: '已退出' }, // its terminal ended
    { run: 'r5', terminal: 'x5', context: 'root:/w/other', state: 'working', title: '别的' },
  ];
  const terms = new Map([['x1', { id: 'x1', context: 'root:/w/a' }], ['x2', { id: 'x2', context: 'task:t' }], ['x3', { id: 'x3', context: 'task:t' }],
    ['x4', { id: 'x4', context: 'task:t', alive: false }], ['s1', { id: 's1', context: 'root:/w/a' }], ['s2', { id: 's2', context: 'task:t', alive: false }], ['s3', { id: 's3', context: 'root:/w/other' }]]);
  const r = retireRunning(ctxs, cards, terms);
  assert.deepEqual(r.agents.map((a) => [a.run, a.title, a.state]), [['r2', 'claude', '等你确认'], ['r3', '改卡片', '工作中'], ['r1', '补测', '空闲']]);
  assert.equal(r.busy, 2);
  assert.equal(r.shells, 1);
  assert.deepEqual(retireRunning(ctxs, [], new Map()), { agents: [], busy: 0, shells: 0 });
});

test('task progress: the Agent cell and what it changes in the summary (FT103-02)', () => {
  const now = Date.parse('2026-11-06T10:00:00Z');
  const at = (min) => new Date(now - min * 60000).toISOString();
  const terms = new Map([['x1', {}], ['x2', {}], ['x3', {}], ['x4', { alive: false }]]);
  const cards = [
    { run: 'r1', terminal: 'x1', cwd: '/w/a', state: 'working', stateStartedAt: at(3), title: '改卡片' },
    { run: 'r2', terminal: 'x2', cwd: '/w/a/sub', state: 'waiting', stateStartedAt: at(1), title: '补测' },
    { run: 'r3', terminal: 'x3', cwd: '/w/b', state: 'done', stateStartedAt: at(5) },
    { run: 'r4', terminal: 'x4', cwd: '/w/c', state: 'working', stateStartedAt: at(1) },
    { run: 'r5', terminal: 'x1', cwd: '/w/ab', state: 'working', stateStartedAt: at(1) },
  ];
  for (const [root, want] of [
    ['/w/a', ['等你回答', 'waiting', 'r2']], // the one needing the user most
    ['/w/b', ['完成', 'done', 'r3']],
    ['/w/c', ['没有 Agent', undefined, undefined]], // its terminal ended
    ['/w/d', ['没有 Agent', undefined, undefined]],
  ]) {
    const c = progressAgentCell(cards, root, terms, now);
    assert.deepEqual([c.text, c.agent, c.run], want, root);
    assert.equal(c.key, 'agent');
  }
  assert.equal(progressAgentCell(cards.slice(0, 1), '/w/a', terms, now).text, '工作中 · 3 分钟');
  assert.equal(progressAgentCell([{ ...cards[0], stateStartedAt: at(0.2) }], '/w/a', terms, now).text, '工作中 · 不到 1 分钟');
  const row = (name, agent, needs) => ({ name, cells: [{ key: 'agent', agent }, ...needs.map((need) => ({ need }))] });
  assert.equal(progressSummary([row('a', 'working', ['提交', '推送']), row('b', 'waiting', ['提交']), row('c', 'done', ['提交'])]),
    'b 的 Agent 在等你回答。还差：a 推送；b 提交；c 提交。a 的 Agent 还在改');
  assert.equal(progressSummary([row('a', 'working', ['提交'])]), 'a 的 Agent 还在改');
  assert.equal(progressSummary([row('a', 'done', [])]), '各仓库都没有剩下的事');
});

// FT54-04: one CLI row per chosen repo; a row never changed by hand follows the first.
test('per-repo CLI rows: default, mixed, a repo left out, roles', () => {
  const roles = [{ name: 'coder', cli: 'Codex', autonomy: 'full', available: true }];
  const row = (path, value, touched = false) => ({ path, value, touched });
  for (const [label, rows, want] of [
    ['default: every row follows the first', [row('/a', 'Claude'), row('/b', 'Codex'), row('/c', '')], { profiles: { '/a': 'Claude', '/b': 'Claude', '/c': 'Claude' } }],
    ['mixed: a changed row keeps its own CLI', [row('/a', 'Claude'), row('/b', 'Codex', true), row('/c', 'Codex')], { profiles: { '/a': 'Claude', '/b': 'Codex', '/c': 'Claude' } }],
    ['不启动 on one repo', [row('/a', 'Claude'), row('/b', SKIP_PICK, true)], { profiles: { '/a': 'Claude' } }],
    ['不启动 on the first: untouched rows follow it', [row('/a', SKIP_PICK), row('/b', 'Codex'), row('/c', 'Codex', true)], { profiles: { '/c': 'Codex' } }],
    ['a team role starts the role\'s CLI', [row('/a', 'Claude'), row('/b', ROLE_PICK + 'coder', true)], { profiles: { '/a': 'Claude', '/b': 'Codex' } }],
    ['every repo left out', [row('/a', SKIP_PICK)], { error: '所有仓库都选了「不启动」；不需要 Agent 就取消勾选' }],
    ['no usable CLI', [row('/a', '')], { error: '选择要启动的 Agent CLI' }],
    ['a role no longer in the table', [row('/a', ROLE_PICK + 'gone')], { error: '角色 gone 不在团队角色表里' }],
  ]) assert.deepEqual(launchProfiles(rows, roles), want, label);
});

test('a role option is usable only at full autonomy on an available CLI', () => {
  assert.deepEqual(roleOption({ name: 'coder', cli: 'Codex', autonomy: 'full', available: true }), { value: ROLE_PICK + 'coder', label: '角色 coder（Codex）', disabled: false, title: '' });
  const ro = roleOption({ name: 'reviewer', cli: 'Codex', autonomy: 'readonly', available: true });
  assert.equal(ro.disabled, true);
  assert.equal(ro.title, '角色 reviewer 是「只读」，这里启动的 Agent 只能完全自主，不能按角色的权限档启动');
  assert.equal(roleOption({ name: 'coder', cli: 'X', autonomy: 'full', available: false }).disabled, true);
});

test('launches: worktrees by source repo; a left-out repo is still a sibling', () => {
  const repos = [{ name: 'a', root: '/r/a', path: '/r/a/wt/t' }, { name: 'b', root: '/r/b', path: '/r/b/wt/t' }, { name: 'c', root: '/r/c', path: '/r/c/wt/t' }];
  assert.deepEqual(taskLaunches(repos, { '/r/a': 'Claude', '/r/c': 'Codex' }), {
    all: [{ name: 'a', path: '/r/a/wt/t' }, { name: 'b', path: '/r/b/wt/t' }, { name: 'c', path: '/r/c/wt/t' }],
    starts: [{ name: 'a', path: '/r/a/wt/t', profile: 'Claude' }, { name: 'c', path: '/r/c/wt/t', profile: 'Codex' }],
  });
});

import { claimPending } from '../../js/taskflow-model.js';

test('reload resume claims a task only by its create nonce (BG251-01)', () => {
  const ws = { id: 'w1', tasks: [{ name: 'feat-a', roots: ['/r/a'], nonce: 'n-1' }, { name: 'feat-old', roots: ['/r/o'] }] };
  for (const [e, want] of [
    [{ ws: 'w1', name: 'feat-a', nonce: 'n-1' }, 'feat-a'],
    // refused for the name: the task there is another request's
    [{ ws: 'w1', name: 'feat-a', nonce: 'n-2' }, 'taken'],
    [{ ws: 'w1', name: 'feat-old', nonce: 'n-3' }, 'taken'],
    [{ ws: 'w1', name: 'feat-a' }, 'taken'],
    [{ ws: 'w1', name: 'feat-none', nonce: 'n-4' }, 'missing'],
  ]) {
    const got = claimPending(ws, e);
    assert.equal(got.task?.name || got.why, want, JSON.stringify(e));
  }
  assert.equal(claimPending(undefined, { name: 'feat-a', nonce: 'n-1' }).why, 'missing');
});

import { startedPaths } from '../../js/taskflow-model.js';

test('reload resume: a held launch counts as started, an ended or plain terminal does not', () => {
  const roots = ['/w/a', '/w/b', '/w/c', '/w/d'];
  const terms = [{ agent: true, cwd: '/w/a' }, { agent: true, alive: false, cwd: '/w/b' }, { agent: false, cwd: '/w/c' }, { agent: true, cwd: '/elsewhere' }];
  assert.deepEqual([...startedPaths(terms, [{ cwd: '/w/d', state: 'waiting' }], roots)].sort(), ['/w/a', '/w/d']);
  assert.deepEqual([...startedPaths(terms, null, roots)], ['/w/a']);
});
