// node --test vscode-ext/loom-bridge/test — keyboard order of the review
// view (RV-15), the comment list scope (RV-12) and state filters (RV-16).
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const nav = require('../review-nav');
const m = require('../review-model');

const group = (repo, files, viewed = []) => ({ repo, compare: { kind: 'worktree', repo }, files: files.map((p) => (typeof p === 'string' ? { path: p, status: 'M' } : p)), viewed: new Set(viewed) });

test('files go in the tree order across repositories, skipping viewed and deleted ones', () => {
  const a = group('/w/a', ['z.go', 'src/b.go', 'src/a.go', { path: 'gone.go', status: 'D' }], ['src/b.go']);
  const b = group('/w/b', ['x.go']);
  const order = nav.fileOrder([a, b], { layout: 'tree' });
  // tree: directories first, then files by name
  assert.deepEqual(order.map((e) => `${e.repo}:${e.path}`), ['/w/a:src/a.go', '/w/a:src/b.go', '/w/a:gone.go', '/w/a:z.go', '/w/b:x.go']);
  const next = (cur, dir) => { const e = nav.nextUnviewed(order, cur, dir); return e && `${e.repo}:${e.path}`; };
  assert.equal(next(null, 1), '/w/a:src/a.go', 'nothing open: the first file to look at');
  assert.equal(next({ repo: '/w/a', path: 'src/a.go' }, 1), '/w/a:z.go', 'viewed src/b.go and deleted gone.go are skipped');
  assert.equal(next({ repo: '/w/a', path: 'z.go' }, 1), '/w/b:x.go', 'into the next repository');
  assert.equal(next({ repo: '/w/b', path: 'x.go' }, 1), '/w/a:src/a.go', 'wraps around');
  assert.equal(next({ repo: '/w/a', path: 'src/a.go' }, -1), '/w/b:x.go', 'backwards wraps too');
  assert.equal(next(null, -1), '/w/b:x.go');
  assert.deepEqual(nav.fileOrder([a], { layout: 'flat' }).map((e) => e.path), ['gone.go', 'src/a.go', 'src/b.go', 'z.go'], 'flat layout: by path');
  assert.deepEqual(nav.fileOrder([a], { filter: 'src' }).map((e) => e.path), ['src/a.go', 'src/b.go'], 'the filter applies');
  a.viewed = new Set(['src/a.go', 'src/b.go', 'z.go']);
  b.viewed = new Set(['x.go']);
  assert.equal(next({ repo: '/w/a', path: 'z.go' }, 1), null, 'all looked at');
  b.viewed = new Set();
  assert.equal(next({ repo: '/w/b', path: 'x.go' }, 1), '/w/b:x.go', 'the current file when it is the only one left');
});

test('comments go by file and line; the cursor or the last visited one decides where next is', () => {
  const n = (id, path, line, extra) => ({ id, repo: '/w/a', path, startLine: line, endLine: line, status: 'pending', ...extra });
  const notes = [n('c', 'b.go', 9), n('a', 'a.go', 5), n('done', 'a.go', 7, { status: 'resolved' }), n('b', 'a.go', 5), n('new', 'c.go', 1, { status: 'resolved', unread: true })];
  const list = nav.noteOrder(notes);
  assert.deepEqual(list.map((e) => e.note.id), ['a', 'b', 'c', 'new'], 'resolved ones are skipped unless they have a new answer');
  const go = (cur, dir = 1) => nav.nextNote(list, cur, dir).id;
  assert.equal(go({}), 'a');
  assert.equal(go({}, -1), 'new');
  assert.equal(go({ abs: '/w/a/a.go', line: 6 }), 'c', 'from the cursor: the next one after it');
  assert.equal(go({ abs: '/w/a/a.go', line: 6 }, -1), 'b');
  assert.equal(go({ id: 'a', abs: '/w/a/a.go', line: 5 }), 'b', 'two comments on one line: the last visited one goes on to the other');
  assert.equal(go({ id: 'a', abs: '/w/a/b.go', line: 1 }), 'c', 'the cursor moved away: the cursor wins');
  assert.equal(go({ abs: '/w/a/z.go', line: 1 }), 'a', 'after the last one: wraps');
  assert.equal(go({ id: 'new' }), 'a');
});

test('the comment list shows open comments on the compared files unless asked for more (RV-12)', () => {
  const g = group('/w/a', ['src/a.go']);
  const notes = [
    { id: 1, repo: '/w/a', path: 'src/a.go', status: 'pending' },
    { id: 2, repo: '/w/a', path: 'src/a.go', status: 'resolved' },
    { id: 3, repo: '/w/a', path: 'other.go', status: 'pending' },
    { id: 4, repo: '/w/b', path: 'x.go', status: 'answered' },
    { id: 5, repo: '/w/a', path: 'src/a.go', status: 'resolved', unread: true },
    { id: 6, repo: '/w/b', path: 'y.go', status: 'answered', unread: true },
  ];
  const ids = (scope, groups = [g]) => nav.notesInView(notes, groups, scope).map((n) => n.id);
  assert.deepEqual(ids({}), [1, 5, 6], 'a new answer is listed wherever it is');
  assert.deepEqual(ids({ resolved: true }), [1, 2, 5, 6]);
  assert.deepEqual(ids({ others: true }), [1, 3, 4, 5, 6]);
  assert.deepEqual(ids({}, []), [1, 3, 4, 5, 6], 'nothing compared yet: every file counts');
  assert.match(nav.noteScopeText({}), /当前对比的文件上未解决/);
  assert.deepEqual([...nav.commentCounts(notes, '/w/a')], [['src/a.go', 1], ['other.go', 1]]);
  assert.deepEqual(nav.viewedCount([group('/w/a', ['a', 'b', { path: 'c', status: 'D' }], ['a'])]), { viewed: 1, total: 2 });
});

test('state terms in the file filter (RV-16)', () => {
  const g = group('/w/a', [
    { path: 'src/a.go', status: 'M' }, { path: 'src/a_test.go', status: 'A', test: true },
    { path: 'old.go', status: 'D' }, { path: 'docs/x.md', status: 'M' },
  ], ['docs/x.md']);
  const paths = (filter, commented) => m.fileEntries(g, { filter, commented }).map((f) => f.path);
  assert.deepEqual(paths('is:unviewed'), ['src/a.go', 'src/a_test.go']);
  assert.deepEqual(paths('is:viewed'), ['docs/x.md']);
  assert.deepEqual(paths('is:test'), ['src/a_test.go']);
  assert.deepEqual(paths('is:prod'), ['docs/x.md', 'old.go', 'src/a.go']);
  assert.deepEqual(paths('status:D'), ['old.go']);
  assert.deepEqual(paths('status:am'), ['docs/x.md', 'src/a.go', 'src/a_test.go']);
  assert.deepEqual(paths('src is:unviewed is:prod'), ['src/a.go'], 'words and terms combine');
  assert.deepEqual(paths('is:commented', new Map([['src/a.go', 2]])), ['src/a.go']);
  assert.deepEqual(paths('is:commented'), []);
  assert.deepEqual(paths('IS:Unviewed'), ['src/a.go', 'src/a_test.go'], 'case-insensitive');
  assert.deepEqual(paths('is:nonsense'), [], 'an unknown term is a path word');
  assert.deepEqual(m.parseFilter('a is:test status:M'), { words: ['a'], is: ['test'], status: 'M' });
});

test('a comment nobody was asked about says so (RV-11)', () => {
  assert.equal(m.noteLabel({ status: 'pending' }), '未发送');
  assert.equal(m.noteLabel({ status: 'pending', sentToAgent: true }), '待回答 · 已发给 Agent');
  assert.equal(m.noteLabel({ status: 'answered' }), '已回答');
  assert.equal(m.noteLabel({ status: 'pending', mr: { published: true } }), '待回答 · 已发布到 MR', 'an MR comment is not an unsent Agent question');
  assert.ok(m.unsent({ status: 'pending' }) && !m.unsent({ status: 'resolved' }));
});

test('a comment on an older commit is drawn at the compared head, but stays on its own version (RV-09)', () => {
  const H = 'c'.repeat(40), OLD = 'a1'.repeat(20);
  const n = { id: 'n1', repo: '/w/r', path: 'a.go', ref: OLD, side: 'new', startLine: 3, endLine: 3, status: 'pending', mr: { url: 'u' }, onto: { ref: H, startLine: 5, endLine: 5, outdated: false } };
  const c = m.ontoCopy(n);
  assert.deepEqual([c.ref, c.startLine, c.endLine, c.outdated, c.movedFrom, c.onto], [H, 5, 5, false, OLD, undefined]);
  assert.ok(m.noteOnDocument(c, '/w/r/a.go', H) && !m.noteOnDocument(c, '/w/r/a.go', OLD));
  assert.equal(n.ref, OLD, 'the thread itself is untouched');
  assert.match(m.noteLabel(c), /写在 a1a1a1a1 上$/);
  const mr = { url: 'u', repo: '/w/r', head: H };
  assert.match(m.publishBlock(c, mr, { kind: 'mr', head: H, base: 'b'.repeat(40) }), /只是在当前版本上的显示位置/, 'the drawn copy is never publishable at the new head');
  assert.equal(m.ontoCopy({ ...n, onto: undefined }), null);
  assert.equal(m.ontoCopy({ ...n, onto: { ref: OLD } }), null);
});

test('comments sent with 让 Agent 改 say whether their code changed since; is:untouched finds the rest (FT71-03)', () => {
  assert.equal(m.noteLabel({ status: 'pending', sentToAgent: true, touched: 'changed' }), '待回答 · 已发给 Agent · 发出后已改动');
  assert.equal(m.noteLabel({ status: 'answered', sentToAgent: true, touched: 'unchanged' }), '已回答 · 已发给 Agent · 发出后未改动');
  assert.equal(m.noteLabel({ status: 'pending', sentToAgent: true }), '待回答 · 已发给 Agent', 'no mark when loomd could not compare');
  const g = group('/w/a', ['src/a.go', 'src/b.go', 'src/c.go']);
  const notes = [
    { id: 1, repo: '/w/a', path: 'src/a.go', status: 'pending', sentToAgent: true, touched: 'changed' },
    { id: 2, repo: '/w/a', path: 'src/b.go', status: 'pending', sentToAgent: true, touched: 'unchanged' },
    { id: 3, repo: '/w/a', path: 'elsewhere.go', status: 'answered', sentToAgent: true, touched: 'unchanged' },
    { id: 4, repo: '/w/a', path: 'src/c.go', status: 'pending' },
    { id: 5, repo: '/w/b', path: 'src/b.go', status: 'pending', touched: 'unchanged' },
  ];
  assert.deepEqual(m.parseFilter('is:untouched').is, ['untouched']);
  const untouched = nav.untouchedPaths(notes, '/w/a');
  assert.deepEqual([...untouched], ['src/b.go', 'elsewhere.go']);
  assert.deepEqual(m.fileEntries(g, { filter: 'is:untouched', untouched }).map((f) => f.path), ['src/b.go']);
  assert.deepEqual(m.fileEntries(g, { filter: 'is:untouched' }).map((f) => f.path), []);
  // The comment list shows exactly the untouched ones, on any file.
  const ids = (filter) => nav.notesInView(notes, [g], {}, filter).map((n) => n.id);
  assert.deepEqual(ids('is:untouched'), [2, 3, 5]);
  assert.deepEqual(ids('src is:untouched'), [2, 3, 5], 'path words filter files, not comments');
  assert.deepEqual(ids(''), [1, 2, 4]);
});

test('generated files are counted apart, need no look and come last (FT71-02)', () => {
  const g = group('/w/a', [
    { path: 'go.sum', status: 'M', generated: true }, { path: 'src/a.go', status: 'M' },
    { path: 'web/vendor/x.js', status: 'A', generated: true }, { path: 'src/a_test.go', status: 'M', test: true },
  ], ['src/a_test.go']);
  assert.deepEqual(m.parseFilter('is:generated').is, ['generated']);
  const paths = (filter) => m.fileEntries(g, { filter }).map((f) => f.path);
  assert.deepEqual(paths('is:generated'), ['go.sum', 'web/vendor/x.js']);
  assert.deepEqual(paths('is:prod'), ['src/a.go'], 'generated is not 正式');
  assert.deepEqual(nav.viewedCount([g]), { viewed: 1, total: 2 }, '已看 x/y leaves generated files out');
  const order = nav.fileOrder([g], {}).map((e) => e.path);
  assert.deepEqual(order, ['src/a_test.go', 'src/a.go', 'go.sum', 'web/vendor/x.js'], 'keyboard order matches the view (tree order), generated last');
  assert.deepEqual(nav.nextUnviewed(nav.fileOrder([g], {}), { repo: '/w/a', path: 'src/a.go' })?.path, 'src/a.go', 'next unviewed skips generated files');
  const sum = m.sumTotals([{ totals: { files: 4, added: 4, removed: 0, prod: { files: 1, added: 1, removed: 0 }, test: { files: 1, added: 1, removed: 0 }, generated: { files: 2, added: 2, removed: 0 } } }]);
  assert.deepEqual(sum.generated, { files: 2, added: 2, removed: 0 });
});

test('VSC-08: nextNote advances cleanly past outdated comments anchored at line 1 without looping', () => {
  const n = (id, path, line, extra) => ({ id, repo: '/w/a', path, startLine: line, endLine: line, status: 'pending', ...extra });
  const list = nav.noteOrder([
    n('old1', 'a.go', 20, { outdated: true }),
    n('n2', 'a.go', 25),
    n('old2', 'b.go', 40, { outdated: true }),
  ]);
  assert.deepEqual(list.map((e) => e.note.id), ['old1', 'n2', 'old2']);

  // Sitting on outdated old1 at line 1 must advance forward to n2 (not loop back to old1).
  assert.equal(nav.nextNote(list, { id: 'old1', abs: '/w/a/a.go', line: 1 }, 1).id, 'n2');
  // Stepping backward from outdated old1 at line 1 wraps to old2.
  assert.equal(nav.nextNote(list, { id: 'old1', abs: '/w/a/a.go', line: 1 }, -1).id, 'old2');
  // Sitting on outdated old2 at line 1 wraps forward to old1 and backward to n2.
  assert.equal(nav.nextNote(list, { id: 'old2', abs: '/w/a/b.go', line: 1 }, 1).id, 'old1');
  assert.equal(nav.nextNote(list, { id: 'old2', abs: '/w/a/b.go', line: 1 }, -1).id, 'n2');
  // If cursor moved away from line 1 (e.g. to line 22), cursor position still wins.
  assert.equal(nav.nextNote(list, { id: 'old1', abs: '/w/a/a.go', line: 22 }, 1).id, 'n2');
});
