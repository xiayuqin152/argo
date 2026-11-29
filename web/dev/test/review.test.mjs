// node --test web/dev/test/  — review & comments web contracts (web/docs/review.md)
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  refOk, refError, reviewMessage, setMrParser, mrSupported, parseCount, countsFor, countLabel, pickedTarget, requestIdOk,
  cleanNote, notePayload, resolveNoteTarget, NOTE_MAX, sentLine, agentRepoLabel, looseLine,
} from '../../js/review-format.js';

test('note text masks credentials before the character cap', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const text = '文'.repeat(NOTE_MAX - 8) + secret;
  const masked = cleanNote(text);
  assert.equal(masked.length, NOTE_MAX - 5);
  assert.equal(masked.slice(-8), '文'.repeat(5) + '***');
  assert.equal(cleanNote('Authorization: Bearer ' + secret), 'Authorization: Bearer ***');
});

test('refs: same rule as Argo, no option-looking or range refs', () => {
  for (const r of ['main', 'origin/main', 'feat/billing-v2', 'HEAD~1', 'v1.2.3', 'a1b2c3d', 'HEAD^', 'user@x']) assert.ok(refOk(r), r);
  for (const r of ['', '-x', '--output=/tmp/x', 'a..b', 'a b', 'a;b', 'x'.repeat(101), 'a:b', null, 3]) assert.ok(!refOk(r), String(r));
});
test('a rejected ref says a branch, tag or commit is expected, with examples', () => {
  assert.equal(refError('对比', '--output=/tmp/x'), '对比「--output=/tmp/x」不是有效的分支、标签或提交，请重新输入，例如 main、v1.2、a1b2c3d');
  assert.throws(() => reviewMessage({ context: 'root:/a', mode: 'refs', base: 'main', head: '-x' }), { message: refError('对比', '-x') });
  assert.throws(() => reviewMessage({ context: 'root:/a', mode: 'branch', base: 'a..b' }), { message: refError('基准', 'a..b') });
});

// MR links are site-specific (web/js/ext registers its parser, see ext.test.mjs);
// the core only knows "a parser said yes / no".
const stubParser = (s) => (/^[a-z]+\/[a-z]+!\d+$/.test(String(s).trim()) ? { mr: String(s).trim() } : { error: '不是 MR' });
test('MR mode is off until a parser is registered', () => {
  setMrParser(null);
  assert.ok(!mrSupported());
  assert.throws(() => reviewMessage({ context: 'root:/r/a', mode: 'mr', mr: 'ad/x!3' }), /没有开启 MR 审阅/);
  setMrParser(stubParser);
  assert.ok(mrSupported());
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', mode: 'mr', mr: ' ad/x!3 ' }), { type: 'review', context: 'root:/r/a', mode: 'mr', mr: 'ad/x!3' });
  assert.throws(() => reviewMessage({ context: 'root:/r/a', mode: 'mr', mr: 'nope' }), /不是 MR/);
});

test('review message: per mode, only the fields that mode takes', () => {
  setMrParser(stubParser);
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', repo: '/r/a', mode: 'worktree', base: 'x', head: 'y' }), { type: 'review', context: 'root:/r/a', mode: 'worktree', repo: '/r/a' });
  assert.deepEqual(reviewMessage({ context: 'task:t', mode: 'worktree' }), { type: 'review', context: 'task:t', mode: 'worktree' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', repo: '/r/a', mode: 'branch', base: ' origin/main ', head: 'ignored' }), { type: 'review', context: 'root:/r/a', mode: 'branch', repo: '/r/a', base: 'origin/main' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', repo: '/r/a', mode: 'branch', base: '' }), { type: 'review', context: 'root:/r/a', mode: 'branch', repo: '/r/a' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', mode: 'refs', base: 'v1', head: 'v2' }), { type: 'review', context: 'root:/r/a', mode: 'refs', base: 'v1', head: 'v2' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', repo: '/r/a', mode: 'agent', run: 'run-1' }), { type: 'review', context: 'root:/r/a', mode: 'agent', repo: '/r/a', run: 'run-1' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', mode: 'mr', mr: 'ad/x!3' }), { type: 'review', context: 'root:/r/a', mode: 'mr', mr: 'ad/x!3' });
});
test('review message: bad input throws a readable error', () => {
  const bad = [
    { context: '', mode: 'worktree' }, { context: 'root:/a', mode: 'nope' }, { context: 'root:/a', mode: 'worktree', repo: 'rel/path' },
    { context: 'root:/a', mode: 'branch', base: '--upload-pack=x' }, { context: 'root:/a', mode: 'refs', base: 'main' },
    { context: 'root:/a', mode: 'refs', base: 'main', head: 'a..b' }, { context: 'root:/a', mode: 'agent' },
    { context: 'root:/a', mode: 'mr', mr: 'https://github.com/a/b/pull/1' },
  ];
  setMrParser(stubParser);
  for (const b of bad) assert.throws(() => reviewMessage(b), (e) => typeof e.message === 'string' && /[一-鿿]/.test(e.message), JSON.stringify(b));
});

test('counts: parse, sum over a context, label', () => {
  assert.deepEqual(parseCount({ type: 'notes', repo: '/r/a', open: 3, unread: 1 }), { repo: '/r/a', open: 3, unread: 1 });
  assert.deepEqual(parseCount({ repo: '/r/a', open: -2, unread: 'x' }), { repo: '/r/a', open: 0, unread: 0 });
  assert.equal(parseCount({ open: 1 }), null);
  assert.equal(parseCount(null), null);
  const m = new Map([['/r/a', { open: 2, unread: 1 }], ['/r/b', { open: 1, unread: 0 }]]);
  assert.deepEqual(countsFor(m, ['/r/a', '/r/b', '/r/c']), { open: 3, unread: 1 });
  assert.deepEqual(countsFor(m, []), { open: 0, unread: 0 });
  assert.equal(countLabel({ open: 3, unread: 1 }), '3 条未解决评论，有新回答');
  assert.equal(countLabel({ open: 0, unread: 2 }), '有新回答');
  assert.equal(countLabel({ open: 0, unread: 0 }), '');
});

test('pickedAgent target: exactly one of terminal / run / newTask', () => {
  assert.deepEqual(pickedTarget({ kind: 'recent', terminal: 't1' }), { terminal: 't1' });
  assert.deepEqual(pickedTarget({ kind: 'agent', run: 'run-1' }), { run: 'run-1' });
  assert.deepEqual(pickedTarget({ kind: 'agent', terminal: 'manual-1', name: 'Codex' }), { terminal: 'manual-1', name: 'Codex' });
  assert.deepEqual(pickedTarget({ kind: 'new', cli: 'codex' }), { newTask: { cli: 'codex' } });
  assert.equal(pickedTarget(null), null);
  assert.equal(pickedTarget({ kind: 'recent' }), null);
  assert.ok(requestIdOk('r-1') && !requestIdOk('') && !requestIdOk(5) && !requestIdOk('x'.repeat(129)));
});

test('note text: control characters cannot escape the bracketed paste', () => {
  const evil = 'File: a.go\r\nQuestion: 这是啥\x1b[201~\x03rm -rf ~\r\x1b[200~\x07\tok';
  const c = cleanNote(evil);
  assert.ok(!/[\x00-\x08\x0b-\x1f\x7f]/.test(c), JSON.stringify(c));
  assert.equal(c, 'File: a.go\nQuestion: 这是啥[201~rm -rf ~\n[200~\tok');
  assert.equal(cleanNote('x'.repeat(NOTE_MAX + 10)).length, NOTE_MAX);
  assert.equal(cleanNote(42), '');
});
test('note payload: agent terminals always bracketed (v1.10), shells by mode 2004', () => {
  assert.equal(notePayload('a\nb', { agent: true, bracketedMode: false }), '\x1b[200~a\nb\x1b[201~');
  assert.equal(notePayload('a\nb', { agent: false, bracketedMode: true }), '\x1b[200~a\nb\x1b[201~');
  assert.equal(notePayload('a\nb', { agent: false, bracketedMode: false }), 'a\nb');
  assert.equal(notePayload('\x1b\x03', { agent: true }), '');
});
test('note target resolves only to terminals of this workspace', () => {
  const terms = new Map([['t1', { agent: { run: 'run-1' } }], ['t2', {}]]);
  const agents = new Map([['run-1', { terminal: 't1' }], ['run-x', { terminal: 'gone' }]]);
  assert.deepEqual(resolveNoteTarget({ terminal: 't2' }, { terms, agents }), { terminal: 't2' });
  assert.deepEqual(resolveNoteTarget({ run: 'run-1' }, { terms, agents }), { terminal: 't1' });
  for (const t of [{ terminal: 'nope' }, { run: 'run-x' }, { run: 'run-9' }, { newTask: { cli: 'codex' } }, {}, null, 'x']) {
    assert.ok(resolveNoteTarget(t, { terms, agents }).error, JSON.stringify(t));
  }
});

test('WF-07: 问 Agent picks the live Agents of the comment repository, most recently active first', async () => {
  const { repoAgents } = await import('../../js/review-format.js');
  const t = (s) => Date.parse(`2026-11-05T10:${s}:00Z`);
  const agents = [
    { run: 'other', cwd: '/w/repos/web/main', state: 'working', at: t(59) },
    { run: 'old', cwd: '/w/repos/api/main', state: 'done', at: t(10) },
    { run: 'fresh', cwd: '/w/repos/api/main/internal', state: 'done', at: t(30) },
    { run: 'dead', cwd: '/w/repos/api/main', state: 'working', at: t(50), dead: true },
    { run: 'prefix', cwd: '/w/repos/api/main-old', state: 'working', at: t(55) },
    { run: 'busy', cwd: '/w/repos/api/main', state: 'waiting', at: t(5) },
  ];
  const opts = { cwdOf: (a) => a.cwd, alive: (a) => !a.dead, since: (a) => a.at };
  assert.deepEqual(repoAgents(agents, '/w/repos/api/main', opts).map((a) => a.run), ['busy', 'fresh', 'old'],
    'only this repository (not a sibling with the same prefix, not a dead one); working/waiting first, then latest state change');
  assert.deepEqual(repoAgents(agents, '/w/repos/api/main/', opts).map((a) => a.run), ['busy', 'fresh', 'old'], 'trailing slash');
  assert.deepEqual(repoAgents(agents, '/w/repos/tools/main', opts), [], 'no Agent there: nothing preselected');
  assert.deepEqual(repoAgents(agents, '', opts), []);
  assert.deepEqual(repoAgents(agents, 'relative', opts), []);
});

// RP-N: an Agent belongs to the innermost repository around its cwd. A
// comment in an outer repository never picks an Agent working in a
// repository nested in it; the repository is matched under each name it has
// (the real path git reports and a workspace root reached through a symlink).
test('RP-N: nested repositories and symlinked roots', async () => {
  const { repoAgents } = await import('../../js/review-format.js');
  const opts = (extra) => ({ cwdOf: (a) => a.cwd, alive: () => true, since: () => 0, ...extra });
  const runs = (repo, agents, extra) => repoAgents(agents, repo, opts(extra)).map((a) => a.run).sort();
  const nested = { gitRoots: ['/w', '/w/repos/api/main', '/w/repos/a[1]*/main'] };
  const agents = [
    { run: 'outer', cwd: '/w/docs' },
    { run: 'inner', cwd: '/w/repos/api/main/src' },
    { run: 'innerTop', cwd: '/w/repos/api/main' },
    { run: 'glob', cwd: '/w/repos/a[1]*/main' },
    { run: 'globSibling', cwd: '/w/repos/a1x/main' },
    { run: 'zh', cwd: '/w/仓库/文档' },
    { run: 'zhNested', cwd: '/w/仓库/子模块/src' },
  ];
  for (const [what, repo, extra, want] of [
    ['outer comment: not the nested repositories\' Agents', '/w', nested, ['globSibling', 'outer', 'zh', 'zhNested']],
    ['inner comment: its own Agents', '/w/repos/api/main', nested, ['inner', 'innerTop']],
    ['wildcard characters are literal', '/w/repos/a[1]*/main', nested, ['glob']],
    ['without known nested roots the old rule stays', '/w', {}, ['glob', 'globSibling', 'inner', 'innerTop', 'outer', 'zh', 'zhNested']],
    ['non-ASCII names', '/w/仓库', { gitRoots: ['/w/仓库/子模块'] }, ['zh']],
  ]) assert.deepEqual(runs(repo, agents, extra), want, what);
  // git reports /srv/data/home/u/r; the workspace root and the Agent use /home/u/r.
  const linked = [{ run: 'viaLink', cwd: '/home/u/r/pkg' }, { run: 'real', cwd: '/srv/data/home/u/r' }, { run: 'nestedViaLink', cwd: '/home/u/r/vendor/x' }];
  assert.deepEqual(runs('/srv/data/home/u/r', linked, { aliases: ['/home/u/r'], gitRoots: ['/home/u/r', '/home/u/r/vendor/x'] }), ['real', 'viaLink'],
    'matched under the symlinked name too; a nested root named through the link still excludes');
});

test('RV-04: a follow-up goes to the thread\'s previous target while it is there', async () => {
  const { followAnswer, pickedTarget } = await import('../../js/review-format.js');
  const agents = new Map([['run-1', { terminal: 't-new' }], ['run-gone', { terminal: 't-dead' }]]);
  const live = (id) => id === 't-new' || id === 't-plain';
  assert.deepEqual(followAnswer({ run: 'run-1', terminal: 't-old', name: 'Claude' }, { agents, live }), { run: 'run-1', name: 'Claude' }, 'the run, even after its terminal changed');
  // BG1-24: the terminal of an Agent that is gone may now run another Agent:
  // never send there without asking; a target with a terminal only (no run
  // to compare) asks too.
  assert.equal(followAnswer({ run: 'run-gone', terminal: 't-plain' }, { agents, live }), null, 'run gone, its terminal reused: ask');
  assert.equal(followAnswer({ terminal: 't-plain' }, { agents, live }), null, 'no run to compare: ask');
  assert.equal(followAnswer({ run: 'run-gone', terminal: 't-dead' }, { agents, live }), null, 'both gone: the user picks again');
  assert.deepEqual(followAnswer({ cli: 'codex', name: '只读解答' }, { agents, live }), { newTask: { cli: 'codex' }, name: '只读解答' });
  assert.equal(followAnswer({ run: 'run-gone', cli: 'codex' }, { agents, live }), null, 'a dead Agent is not replaced by a new task');
  assert.equal(followAnswer(null, { agents, live }), null);
  assert.deepEqual(pickedTarget({ kind: 'agent', run: 'run-1', name: 'Claude Code' }), { run: 'run-1', name: 'Claude Code' });
  assert.deepEqual(pickedTarget({ kind: 'recent', terminal: 't1', run: 'run-1', name: 'C' }), { terminal: 't1', run: 'run-1', name: 'C' }, 'the recent Agent is remembered by its run too');
});

// FT71-01: the compare dialog shows the base it will use and where it comes
// from, per repository; one hint when all repositories agree.
test('FT71-01: default base hint', async () => {
  const { baseHint } = await import('../../js/review-format.js');
  const task = { ref: 'integrate/argo-next', source: 'task', label: 'integrate/argo-next（任务创建时的基准）' };
  const main = { ref: 'main', source: 'main', label: 'main（默认分支）' };
  for (const [what, list, want] of [
    ['one repository', [{ name: 'loom', info: task }], { placeholder: '默认：integrate/argo-next（任务创建时的基准）', label: 'integrate/argo-next（任务创建时的基准）' }],
    ['repositories agree', [{ name: 'a', info: task }, { name: 'b', info: task }], { placeholder: '默认：integrate/argo-next（任务创建时的基准）', label: 'integrate/argo-next（任务创建时的基准）' }],
    ['repositories differ', [{ name: 'a', info: task }, { name: 'b', info: main }], { placeholder: '默认：每个仓库各自的基准（悬停查看）', label: '各仓库的默认基准', title: 'a：integrate/argo-next（任务创建时的基准）\nb：main（默认分支）' }],
    ['not known (yet, or the read failed)', [{ name: 'a', info: null }], { placeholder: '默认 origin/HEAD 指向的分支', label: '' }],
  ]) {
    const got = baseHint(list);
    assert.deepEqual({ placeholder: got.placeholder, label: got.label, ...(got.title ? { title: got.title } : {}) }, want, what);
  }
});

test('FT71-03: the session line counts the comments sent to fix, and 「未改」 opens the review on them', () => {
  assert.equal(sentLine({ total: 0, changed: 0, unchanged: 0, untouched: [] }), null);
  assert.equal(sentLine(null), null);
  assert.deepEqual(sentLine({ total: 5, changed: 4, unchanged: 1, untouched: [{ id: 'a', repo: '/r/a' }] }),
    { lead: '你发的 5 条评论：', changed: '4 条对应代码已改', unchanged: '1 条未改', unknown: '' });
  assert.deepEqual(sentLine({ total: 3, changed: 3, unchanged: 0, untouched: [] }),
    { lead: '你发的 3 条评论：', changed: '3 条对应代码已改', unchanged: '', unknown: '' });
  assert.deepEqual(sentLine({ total: 4, changed: 1, unchanged: 2, untouched: [{}, {}] }),
    { lead: '你发的 4 条评论：', changed: '1 条对应代码已改', unchanged: '2 条未改', unknown: '1 条无法比较' });
  assert.deepEqual(reviewMessage({ context: 'root:/r/a', mode: 'agent', run: 'run-a', repo: '/r/a', filter: ' is:untouched ', note: '0123456789abcdef-01234567' }),
    { type: 'review', context: 'root:/r/a', mode: 'agent', run: 'run-a', repo: '/r/a', filter: 'is:untouched', note: '0123456789abcdef-01234567' });
  assert.equal('note' in reviewMessage({ context: 'root:/r/a', mode: 'agent', run: 'r', note: '../x' }), false, 'a malformed note id is left out (FT126-03 rule)');
  assert.throws(() => reviewMessage({ context: 'root:/r/a', mode: 'agent', run: 'r', filter: 'x'.repeat(201) }), /过滤/);
});

test('FT174-01: a candidate repository names its files, or that it only has commits', () => {
  assert.equal(agentRepoLabel({ name: 'style/exp', files: 7 }), 'style/exp · 7 个文件');
  assert.equal(agentRepoLabel({ name: 'style/main', files: 0, commits: true }), 'style/main · 有提交');
  assert.equal(agentRepoLabel({ name: 'pack/main', files: 0 }), 'pack/main · 没有改动的文件');
});

test('FT174-02: a file left at the workspace root reads name · size · local time', () => {
  const at = new Date(2026, 10, 4, 13, 5).toISOString();
  const now = new Date(2026, 10, 6, 9, 0);
  assert.equal(looseLine({ name: 'main.gcno', size: 7025459, at }, now), 'main.gcno · 6.7 MB · 11 月 4 日 13:05');
  assert.equal(looseLine({ name: 'Base.LogID', size: 0, at }, now), 'Base.LogID · 0 B · 11 月 4 日 13:05');
  assert.equal(looseLine({ name: 'x', size: 2048 }), 'x · 2.0 KB');
});

test('FT126-03 a review message carries a well-formed note id to reveal, nothing else', () => {
  const base = { context: 'root:/w/r', repo: '/w/r', mode: 'agent', run: 'r1' };
  assert.equal(reviewMessage({ ...base, note: 'a1b2-c3d4' }).note, 'a1b2-c3d4');
  for (const note of ['', 'x y', '<img>', 'a'.repeat(200), 7]) assert.equal('note' in reviewMessage({ ...base, note }), false, String(note));
});
