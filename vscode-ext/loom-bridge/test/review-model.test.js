// node --test vscode-ext/loom-bridge/test
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const m = require('../review-model');
const { createClient, qs } = require('../review-client');

const files = [
  { path: 'src/app/main.go', status: 'M', added: 3, removed: 1, test: false },
  { path: 'src/app/main_test.go', status: 'A', added: 10, removed: 0, test: true },
  { path: 'src/latest.go', status: 'D', added: 0, removed: 4, test: false },
  { path: 'docs/README.md', status: 'R', oldPath: 'README.md', added: 1, removed: 1, test: false },
  { path: 'a/b/c/deep.txt', status: '?', added: 2, removed: 0, test: false },
];

test('buildTree nests, compacts single-child dirs and sorts dirs first', () => {
  const tree = m.buildTree(m.fileEntries({ files }), 'tree');
  assert.deepEqual(tree.map((n) => `${n.kind}:${n.name}`), ['dir:a/b/c', 'dir:docs', 'dir:src']);
  const src = tree[2];
  assert.deepEqual(src.children.map((n) => `${n.kind}:${n.name}`), ['dir:app', 'file:latest.go']);
  assert.equal(src.children[0].path, 'src/app');
  assert.equal(m.countFiles(tree), 5);
  assert.equal(tree[0].children[0].path, 'a/b/c/deep.txt');
});

test('flat layout lists full paths in order', () => {
  const flat = m.buildTree(m.fileEntries({ files }), 'flat');
  assert.deepEqual(flat.map((n) => n.name), ['a/b/c/deep.txt', 'docs/README.md', 'src/app/main.go', 'src/app/main_test.go', 'src/latest.go']);
});

test('filter words all match, case-insensitive; unchanged only on request', () => {
  const g = { files, unchanged: ['src/app/util.go'] };
  assert.deepEqual(m.fileEntries(g, { filter: 'SRC main' }).map((f) => f.path), ['src/app/main.go', 'src/app/main_test.go']);
  assert.equal(m.fileEntries(g).length, 5);
  const all = m.fileEntries(g, { showUnchanged: true, filter: 'util' });
  assert.equal(all.length, 1);
  assert.equal(all[0].unchanged, true);
});

test('sumTotals adds loomd totals with the 正式/测试 split', () => {
  const g1 = { totals: { files: 2, added: 13, removed: 1, prod: { files: 1, added: 3, removed: 1 }, test: { files: 1, added: 10, removed: 0 } } };
  const g2 = { totals: { files: 1, added: 0, removed: 4, prod: { files: 1, added: 0, removed: 4 }, test: { files: 0, added: 0, removed: 0 } } };
  const s = m.sumTotals([g1, g2, { error: 'x' }]);
  assert.deepEqual(s, { files: 3, added: 13, removed: 5, prod: { files: 2, added: 3, removed: 5 }, test: { files: 1, added: 10, removed: 0 }, generated: { files: 0, added: 0, removed: 0 } });
  assert.equal(m.formatCount(s.prod), '2 个文件 +3 −5');
});

test('diffResources: sides by status and working tree', () => {
  const uri = (rel) => `file:///r/${rel}`;
  const gitUri = (u, ref) => `git:${u}@${ref}`;
  const wt = { base: 'b'.repeat(40), head: '' };
  assert.deepEqual(m.diffResources(wt, files[0], uri, gitUri), ['file:///r/src/app/main.go', `git:file:///r/src/app/main.go@${wt.base}`, 'file:///r/src/app/main.go']);
  assert.deepEqual(m.diffResources(wt, files[1], uri, gitUri), ['file:///r/src/app/main_test.go', undefined, 'file:///r/src/app/main_test.go']);
  assert.deepEqual(m.diffResources(wt, files[2], uri, gitUri), ['file:///r/src/latest.go', `git:file:///r/src/latest.go@${wt.base}`, undefined]);
  // A rename's left side is the old path.
  assert.equal(m.diffResources(wt, files[3], uri, gitUri)[1], `git:file:///r/README.md@${wt.base}`);
  assert.equal(m.diffResources(wt, files[4], uri, gitUri)[1], undefined); // untracked
  const refs = { base: 'b'.repeat(40), head: 'h'.repeat(40) };
  assert.equal(m.diffResources(refs, files[0], uri, gitUri)[2], `git:file:///r/src/app/main.go@${refs.head}`);
  // No commits yet: the base is the empty tree, nothing on the left.
  assert.equal(m.diffResources({ base: m.EMPTY_TREE, head: '' }, files[0], uri, gitUri)[1], undefined);
});

test('normalizeTarget accepts the page message forms', () => {
  assert.deepEqual(m.normalizeTarget({}), { kind: 'worktree' });
  assert.deepEqual(m.normalizeTarget({ mode: 'uncommitted' }), { kind: 'worktree' });
  assert.deepEqual(m.normalizeTarget({ mode: 'branch', base: 'main' }), { kind: 'branch', base: 'main' });
  assert.deepEqual(m.normalizeTarget({ base: 'main', head: 'feat', mode: 'direct' }), { kind: 'refs', base: 'main', head: 'feat', mode: 'direct' });
  assert.deepEqual(m.normalizeTarget({ run: 'r1', title: 'kiro' }), { kind: 'agent', run: 'r1', title: 'kiro' });
  assert.deepEqual(m.normalizeTarget({ mr: 'ad/x!3' }), { kind: 'mr', mr: 'ad/x!3' });
  assert.deepEqual(m.normalizeTarget({ kind: 'branch', committed: true }), { kind: 'branch', committed: true });
  assert.throws(() => m.normalizeTarget({ kind: 'nope' }), /未知的对比对象/);
  assert.throws(() => m.normalizeTarget({ kind: 'refs', mode: 'sideways' }), /mode/);
  assert.deepEqual(m.specParams({ kind: 'branch', base: 'main', committed: true }), { kind: 'branch', base: 'main', committed: '1' });
});

test('labels name each comparison', () => {
  assert.equal(m.targetLabel({ kind: 'worktree' }), '未提交改动');
  assert.equal(m.targetLabel({ kind: 'branch' }, { baseRef: 'origin/main' }), '本分支（相对 origin/main）');
  assert.equal(m.targetLabel({ kind: 'branch', base: 'main', committed: true }), '本分支（相对 main），只看已提交');
  assert.equal(m.targetLabel({ kind: 'refs', base: 'a', head: 'b', mode: 'direct' }), '引用对比 a → b');
  assert.equal(m.targetLabel({ kind: 'refs', base: 'a', head: 'b' }), '引用对比 a → b');
  assert.equal(m.targetLabel({ kind: 'agent', run: 'r1' }), 'Agent 改动 r1');
  assert.equal(m.targetLabel({ kind: 'agent', run: 'r1', title: 'kiro' }), 'Agent 改动：kiro');
  assert.equal(m.targetLabel({ kind: 'mr', mr: 'ad/x!3', title: '修复' }), 'MR ad/x!3：修复');
  assert.equal(m.targetLabel({ kind: 'mr', mr: 'https://code.example.com/ad/x/merge_requests/9', title: '修复' }), 'MR !9：修复');
  assert.equal(m.shortRef('0123456789abcdef0123456789abcdef01234567'), '01234567');
  assert.equal(m.shortRef(''), '工作区');
});

test('header names the object, both ends and the file count', () => {
  assert.equal(m.compareEnds({ kind: 'worktree' }), 'HEAD → 工作区');
  assert.equal(m.compareEnds({ kind: 'branch', base: 'main' }, { baseRef: 'origin/main' }), 'origin/main → 工作区');
  assert.equal(m.compareEnds({ kind: 'branch', committed: true }, { baseRef: 'origin/main', headRef: 'HEAD' }), 'origin/main → HEAD');
  assert.equal(m.compareEnds({ kind: 'agent' }), 'Agent 开始工作时的提交 → 当前工作区');
  assert.equal(m.compareEnds({ kind: 'mr' }, { baseRef: 'origin/master', headRef: 'feat' }), 'origin/master → feat');
  const totals = { files: 7, added: 3, removed: 1 };
  assert.equal(m.viewTitle({ kind: 'worktree' }, { baseRef: 'HEAD' }, totals), '未提交改动 · HEAD → 工作区 · 7 个文件');
  assert.equal(m.viewTitle({ kind: 'mr', mr: 'ad/x!3' }, { baseRef: 'origin/master', headRef: 'feat' }, totals),
    'MR ad/x!3 · origin/master → feat · 7 个文件');
  assert.equal(m.diffTitle({ kind: 'worktree' }, {}, 'src/app/main.go'), 'main.go — 未提交改动（HEAD → 工作区）');
  assert.equal(m.updatedText(0), '');
  const at = new Date(2026, 10, 1, 9, 4, 5).getTime();
  assert.equal(m.updatedText(at), '09:04:05 更新');
});

test('anchor mapping: document side, lines and note bodies', () => {
  const compares = [{ base: 'b'.repeat(40), head: '' }];
  assert.equal(m.docSide('b'.repeat(40), compares), 'old');
  assert.equal(m.docSide('', compares), 'new');
  assert.equal(m.docSide('h'.repeat(40), compares), 'new');
  // A selection ending at column 0 of the next line ends on the line before.
  assert.deepEqual(m.selectionLines({ start: { line: 4 }, end: { line: 7, character: 0 } }), { startLine: 5, endLine: 7 });
  assert.deepEqual(m.selectionLines({ start: { line: 4 }, end: { line: 4, character: 0 } }), { startLine: 5, endLine: 5 });
  assert.deepEqual(m.selectionLines({ start: { line: 4 }, end: { line: 6, character: 3 } }), { startLine: 5, endLine: 7 });
  const doc = { repo: '/w/r', rel: 'src/a.go', side: 'old', ref: 'b'.repeat(40) };
  assert.deepEqual(m.newNoteBody(doc, { startLine: 5, endLine: 7 }, '这是啥', { url: 'https://code.example.com/ad/x/merge_requests/3', head: 'h'.repeat(40) }), {
    repo: '/w/r', path: 'src/a.go', side: 'old', ref: 'b'.repeat(40), startLine: 5, endLine: 7, body: '这是啥',
    mr: 'https://code.example.com/ad/x/merge_requests/3', mrHead: 'h'.repeat(40),
  });
  assert.equal(m.repoOf(['/w/r', '/w/r/sub'], '/w/r/sub/x.go'), '/w/r/sub');
  assert.equal(m.repoOf(['/w/r'], '/w/rx/a.go'), null);
  const note = { repo: '/w/r', path: 'src/a.go', ref: '' };
  assert.ok(m.noteOnDocument(note, '/w/r/src/a.go', ''));
  assert.ok(!m.noteOnDocument(note, '/w/r/src/a.go', 'b'.repeat(40)));
});

test('note labels, authors and menu flags', () => {
  const n = { status: 'answered', unread: true, sentToAgent: true, startLine: 3, endLine: 3, side: 'new', messages: [] };
  assert.equal(m.noteLabel(n), '● 新回答 · 已回答 · 已发给 Agent');
  assert.equal(m.noteLabel({ status: 'pending', outdated: true, from: 'agent:r9' }), '未发送 · 已过时 · 来自 Agent r9');
  assert.deepEqual(m.messageAuthor({ author: 'user', body: 'x' }), { name: '我', agent: false });
  assert.deepEqual(m.messageAuthor({ author: 'agent:r1', cliName: 'codex', body: 'x' }), { name: 'codex', agent: true });
  assert.deepEqual(m.messageAuthor({ author: 'agent:r1', body: 'x' }), { name: 'r1', agent: true });
  assert.equal(m.noteContext(n, null), 'loomNote unresolved unread sent');
  // RV-14: only a note written on this MR's head (or merge base, old side) may be published.
  const H = 'h'.repeat(40), B = 'b'.repeat(40);
  const mr = { url: 'u', repo: '/w/r', head: H };
  const cmp = { kind: 'mr', base: B, head: H };
  const onHead = { status: 'resolved', repo: '/w/r', side: 'new', ref: H, mr: { url: 'u' } };
  assert.equal(m.noteContext(onHead, mr, cmp), 'loomNote resolved publishable');
  assert.equal(m.noteContext({ status: 'resolved', repo: '/w/r', side: 'new', ref: H }, mr, cmp), 'loomNote resolved', 'a note without the MR link');
  assert.equal(m.noteContext({ ...onHead, status: 'pending', mr: { url: 'u', published: true } }, mr, cmp), 'loomNote unresolved');
  assert.equal(m.linesLabel({ startLine: 2, endLine: 4, side: 'old' }), '2-4 (旧版本)');
});

// A trimmed `extcli --json codebase mr …` output (schema checked against
// the real CLI on 2026-10-31; names are placeholders).
const user = (u, name) => ({ Id: '1', Username: u, DisplayName: { Content: name } });
const mrGet = {
  status: 'success',
  data: {
    repository: { path: 'ad/x' },
    merge_request: {
      Number: 3, Status: 'opened', Title: '修复', SourceBranchName: 'feat', TargetBranchName: 'master', CreatedBy: user('dev', '开发者'),
      Versions: [{ SourceCommitId: '1'.repeat(40) }], Reviewers: [{ Reviewer: user('rv', '评审人') }], CheckRunSummaryStatus: 'passed',
      URL: 'https://code.example.com/ad/x/merge_requests/3',
    },
    version: { SourceCommitId: '2'.repeat(40), TargetCommitId: '3'.repeat(40) },
  },
};

test('MR summary and head follow the extcli JSON', () => {
  assert.equal(m.mrHead(mrGet), '2'.repeat(40)); // the current version wins over older ones (breadth-first)
  const s = m.mrSummary({ ref: { url: 'https://code.example.com/ad/x/merge_requests/3' }, info: { title: '修复', headCommit: '2'.repeat(40) }, raw: mrGet, repo: '/w/x', spec: { kind: 'mr', base: 'b', head: 'h' } });
  assert.equal(s.title, '修复');
  assert.equal(s.number, 3);
  assert.equal(s.author, '开发者');
  assert.equal(s.state, 'opened');
  assert.deepEqual(s.reviewers, ['评审人']);
  assert.equal(s.checks, 'passed');
  assert.equal(s.source, 'feat');
  assert.equal(s.head, '2'.repeat(40));
  assert.equal(s.repo, '/w/x');
});

test('MR threads: inline with position, general, review notes; viewed files', () => {
  const raw = {
    data: {
      threads: [
        {
          Id: 't1', Status: 'open', Outdated: false,
          Comments: [{ Id: 'c1', Content: '这里有问题', CreatedAt: '2026-10-31T01:00:00Z', CreatedBy: user('a', '甲') }, { Id: 'c2', Content: '已改', CreatedBy: user('b', '') }],
          Positions: [{ Type: 'content', Side: 'old', Path: 'src/a.go', StartLine: 7, EndLine: 9 }],
        },
        { Id: 't2', Status: 'resolved', Comments: [{ Id: 'c3', Content: '整体不错', CreatedBy: user('c', '丙') }], Positions: null },
      ],
      review_notes: [{ Id: 'r1', Content: '# 评审', ReviewStatus: 'approved', Author: user('d', '丁') }],
    },
  };
  const t = m.mrThreads(raw);
  assert.equal(t.inline.length, 1);
  assert.deepEqual(t.inline[0], {
    id: 't1', status: 'open', outdated: false, path: 'src/a.go', side: 'old', startLine: 7, endLine: 9,
    comments: [{ id: 'c1', author: '甲', body: '这里有问题', at: '2026-10-31T01:00:00Z' }, { id: 'c2', author: 'b', body: '已改', at: '' }],
  });
  assert.equal(t.general[0].status, 'resolved');
  assert.equal(t.reviews[0].author, '丁');
  assert.ok(m.mrThreadOnDocument(t.inline[0], '/w/x', '/w/x/src/a.go', 'old'));
  assert.ok(!m.mrThreadOnDocument(t.inline[0], '/w/x', '/w/x/src/a.go', 'new'));
  const viewed = m.mrViewed({ data: { files: [{ path: 'a', viewed: true }, { path: 'b', viewed: false }], viewed_files: ['c'] } });
  assert.deepEqual([...viewed].sort(), ['a', 'c']);
  assert.deepEqual(m.mrThreads(null), { inline: [], general: [], reviews: [] });
});

test('page message formats', () => {
  assert.deepEqual(m.pickAgentMessage('r1', 'ask', '/w/x'), { type: 'pickAgent', requestId: 'r1', purpose: 'ask', repo: '/w/x' });
  assert.deepEqual(m.pickAgentMessage('r2', 'compare'), { type: 'pickAgent', requestId: 'r2', purpose: 'compare' });
  assert.deepEqual(m.agentTextMessage('r1', { kind: 'terminal', terminal: 't3' }, 'File: x'), { type: 'agentText', requestId: 'r1', target: { kind: 'terminal', terminal: 't3' }, text: 'File: x' });
  assert.deepEqual(m.sendTarget({ kind: 'terminal', terminal: 't3' }), { target: 'terminal', to: { terminal: 't3' } });
  assert.deepEqual(m.sendTarget({ kind: 'focused' }), { target: 'terminal' });
  assert.deepEqual(m.sendTarget({ kind: 'new', cli: 'codex' }), { target: 'new', cli: 'codex' });
  assert.throws(() => m.sendTarget(null), /没有选择/);
  assert.throws(() => m.sendTarget({ kind: 'new' }), /CLI/);
});

test('client builds /api/review requests', async () => {
  const calls = [];
  const c = createClient(async (method, p, body) => {
    calls.push([method, p, body]);
    return null;
  });
  await c.files('/w/x', { kind: 'refs', base: 'a', head: 'b c' }, true);
  await c.files('/w/x', { kind: 'worktree' }, false);
  await c.grep('/w/x', 'h', '-v 中文');
  await c.setViewed('/w/x', '', 'a.go', true);
  await c.updateNote('n1', { resolved: true });
  await c.deleteNote('n1');
  await c.send(['n1'], 'ask', { target: 'new', cli: 'claude' });
  await c.confirmSent('r1');
  await c.mrSubmit('ad/x!3', 'h', ['n1', 'n2']);
  await c.mrComments('ad/x!3', { refresh: true });
  assert.deepEqual(calls, [
    ['GET', '/api/review/files?repo=%2Fw%2Fx&unchanged=1&kind=refs&base=a&head=b%20c', undefined],
    ['GET', '/api/review/files?repo=%2Fw%2Fx&kind=worktree', undefined],
    ['GET', '/api/review/grep?repo=%2Fw%2Fx&ref=h&q=-v%20%E4%B8%AD%E6%96%87', undefined],
    ['POST', '/api/review/viewed', { repo: '/w/x', ref: '', path: 'a.go', viewed: true }],
    ['PUT', '/api/review/notes/n1', { resolved: true }],
    ['DELETE', '/api/review/notes/n1', undefined],
    ['POST', '/api/review/notes/send', { ids: ['n1'], mode: 'ask', instruction: undefined, target: 'new', cli: 'claude' }],
    ['POST', '/api/review/notes/send/confirm', { requestId: 'r1' }],
    ['POST', '/api/review/mr/submit', { mr: 'ad/x!3', head: 'h', notes: ['n1', 'n2'], body: undefined }],
    ['GET', '/api/review/mr/comments?mr=ad%2Fx!3&refresh=1', undefined],
  ]);
  assert.throws(() => c.reply('../x', 'hi'), /id 不合法/);
  assert.equal(qs({ a: ['1', '2'], b: '' }), '?a=1&a=2');
});

test('package.json: every menu command is declared, defaults are set', () => {
  const pkg = JSON.parse(fs.readFileSync(path.join(__dirname, '..', 'package.json'), 'utf8'));
  const declared = new Set(pkg.contributes.commands.map((c) => c.command));
  for (const [where, items] of Object.entries(pkg.contributes.menus)) {
    for (const it of items) assert.ok(declared.has(it.command), `${where}: ${it.command}`);
  }
  assert.deepEqual(pkg.contributes.views.scm.map((v) => v.id), ['loom.review']);
  const d = pkg.contributes.configurationDefaults;
  assert.equal(d['workbench.colorTheme'], 'Default Dark+');
  assert.equal(d['git.blame.editorDecoration.enabled'], true);
  assert.equal(d['git.blame.editorDecoration.template'], '${authorName} · ${authorDate} · ${hashShort} · ${subject}');
  const titles = Object.fromEntries(pkg.contributes.commands.map((c) => [c.command, `${c.category}：${c.title}`]));
  assert.equal(titles['loom.review.compareBranch'], 'Argo：选择审阅范围…');
  assert.equal(titles['loom.review.openMR'], 'Argo：打开 MR…');
});

test('RV-14 publishBlock: only this MR, on its head or merge base', () => {
  const H = 'h'.repeat(40), B = 'b'.repeat(40), O = 'o'.repeat(40);
  const mr = { url: 'mr:9', repo: '/w/r', head: H };
  const cmp = { kind: 'mr', base: B, head: H };
  const n = { repo: '/w/r', path: 'a.go', side: 'new', ref: H, startLine: 4, endLine: 4, mr: { url: 'mr:9' }, messages: [{ body: '这行？' }] };
  assert.equal(m.publishBlock(n, mr, cmp), '');
  assert.equal(m.publishBlock({ ...n, side: 'old', ref: B }, mr, cmp), '');
  assert.match(m.publishBlock({ ...n, mr: undefined }, mr, cmp), /不是在这个 MR 上写的/);
  assert.match(m.publishBlock({ ...n, mr: { url: 'mr:8' } }, mr, cmp), /不是在这个 MR 上写的/);
  assert.match(m.publishBlock({ ...n, ref: '' }, mr, cmp), /工作区/);
  assert.match(m.publishBlock({ ...n, ref: O }, mr, cmp), /不是 MR 现在的版本/);
  assert.match(m.publishBlock({ ...n, side: 'old', ref: H }, mr, cmp), /不是 MR 现在的版本/);
  assert.match(m.publishBlock({ ...n, repo: '/w/x' }, mr, cmp), /不是在这个 MR 上写的/);
  assert.match(m.publishBlock({ ...n, outdated: true }, mr, cmp), /过时/);
  assert.match(m.publishBlock({ ...n, mr: { url: 'mr:9', published: true } }, mr, cmp), /已发布/);
  assert.match(m.publishBlock(n, mr, null), /MR 的对比/, 'no MR comparison loaded: nothing is publishable');
  assert.match(m.publishBlock(n, mr, { ...cmp, head: O }), /MR 的对比/, 'a view of another head');
  assert.match(m.publishBlock(n, null, cmp), /没有打开的 MR/);
  assert.equal(m.publishLine(n), 'a.go:4　这行？');
  assert.equal(m.publishLine({ ...n, side: 'old', startLine: 1, endLine: 2, messages: [{ body: 'x'.repeat(60) + '\n第二行' }] }), `a.go:1-2 (旧版本)　${'x'.repeat(40)}…`);
});

test('RV-02 notesByRepo keeps each repository on its own, in first-seen order', () => {
  const list = [{ id: 1, repo: '/w/b' }, { id: 2, repo: '/w/a' }, { id: 3, repo: '/w/b' }];
  assert.deepEqual(m.notesByRepo(list).map((g) => [g.repo, g.notes.map((n) => n.id)]), [['/w/b', [1, 3]], ['/w/a', [2]]]);
  assert.deepEqual(m.pickAgentMessage('r3', 'handoff', '/w/a'), { type: 'pickAgent', requestId: 'r3', purpose: 'handoff', repo: '/w/a' });
});

test('outdated threads show their original code and get the re-anchor action (RV-08)', () => {
  const n = { status: 'pending', outdated: true, startLine: 12, endLine: 14, side: 'new', anchor: { selected: 'func A() {\n  x()\n}' }, messages: [] };
  assert.equal(m.noteLabel(n), '未发送 · 已过时（原在第 12-14 行）'); // RV-11 (review_more): never sent
  assert.match(m.noteContext(n, null), /\boutdated\b/);
  const block = m.anchorBlock(n);
  assert.match(block, /评论时第 12-14 行的代码/);
  assert.match(block, /```\nfunc A\(\) \{\n  x\(\)\n\}\n```/);
  assert.match(m.anchorBlock({ ...n, anchor: { selected: 'a ``` b' } }), /~~~~\na ``` b\n~~~~/, 'a fence inside the code does not end the block');
  assert.equal(m.anchorBlock({ ...n, anchor: { selected: '' } }), '');
  assert.match(m.noteContext({ ...n, outdated: false, sentTo: { run: 'r' } }, null), /\bsent\b/);
});

test('follow-up targets and send targets (RV-04)', () => {
  assert.deepEqual(m.followTarget({ sentTo: { run: 'r1', terminal: 't1', name: 'C', extra: 'x' } }), { run: 'r1', terminal: 't1', name: 'C' });
  assert.deepEqual(m.followTarget({ sentTo: { cli: 'codex' } }), { cli: 'codex' });
  assert.equal(m.followTarget({ sentTo: { name: 'only a name' } }), null);
  assert.equal(m.followTarget({}), null);
  assert.deepEqual(m.sendTarget({ newTask: { cli: 'codex' }, name: 'x' }), { target: 'new', cli: 'codex' });
  assert.deepEqual(m.sendTarget({ run: 'r1', name: 'Claude' }), { target: 'terminal', to: { run: 'r1', name: 'Claude' } });
  assert.deepEqual(m.pickAgentMessage('q', 'followup', '/w/r', { run: 'r1' }), { type: 'pickAgent', requestId: 'q', purpose: 'followup', repo: '/w/r', target: { run: 'r1' } });
});

test('FT71-01: a default base names its source', () => {
  assert.equal(m.compareEnds({ kind: 'branch' }, { baseRef: 'integrate/argo-next', baseSource: 'task' }), 'integrate/argo-next（任务创建时的基准） → 工作区');
  assert.equal(m.compareEnds({ kind: 'branch' }, { baseRef: 'origin/main', baseSource: 'origin' }), 'origin/main（origin/HEAD） → 工作区');
  assert.equal(m.compareEnds({ kind: 'branch', base: 'master' }, { baseRef: 'master' }), 'master → 工作区', 'a base the user gave is shown as is');
  assert.equal(m.compareEnds({ kind: 'branch' }, { baseRef: '0123456789abcdef0123456789abcdef01234567', baseSource: 'task-commit' }), '01234567（任务创建时的基准提交） → 工作区');
});

test('buildTree computes bottom-up fileCount, countFiles falls back without it, and joinPath trims slashes', () => {
  const tree = m.buildTree(m.fileEntries({ files }), 'tree');
  assert.equal(tree[0].fileCount, 1); // a/b/c
  assert.equal(tree[1].fileCount, 1); // docs
  assert.equal(tree[2].fileCount, 3); // src (app/main.go, app/main_test.go, latest.go)
  assert.equal(tree[2].children[0].fileCount, 2); // src/app
  assert.equal(m.countFiles(tree), 5);
  // Fallback when fileCount is absent on hand-built dir nodes.
  assert.equal(m.countFiles([{ kind: 'dir', name: 'x', children: [{ kind: 'file', name: 'a' }, { kind: 'dir', name: 'y', children: [{ kind: 'file', name: 'b' }] }] }]), 2);
  // joinPath trims trailing/leading slashes cleanly.
  assert.equal(m.joinPath('/w/r///', '///src/a.go'), '/w/r/src/a.go');
  assert.equal(m.joinPath('/', '/a.go'), '/a.go');
  assert.equal(m.joinPath('/w/r', 'a.go'), '/w/r/a.go');
});
