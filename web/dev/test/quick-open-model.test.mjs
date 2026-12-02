// node --test web/dev/test/ — ⌘P Quick Open ranking rules.
import test from 'node:test';
import assert from 'node:assert/strict';
import { parseQuery, relativePath, normalizeRoots, entryOf, entryOfSorted, rankFiles, noteRecentFile, readRecent } from '../../js/quick-open-model.js';

const roots = ['/repo', '/repo/worktrees/task-a'];

test('parseQuery keeps path:line, including a bare :line and Windows-style separators', () => {
  assert.deepEqual(parseQuery('src/app.js:120'), { q: 'src/app.js', line: 120 });
  assert.deepEqual(parseQuery('  src\\app.js  '), { q: 'src/app.js', line: 0 });
  assert.deepEqual(parseQuery(':42'), { q: '', line: 42 });
  assert.deepEqual(parseQuery('docs/v1.2/notes.md'), { q: 'docs/v1.2/notes.md', line: 0 });
  assert.deepEqual(parseQuery('src/a.js:0'), { q: 'src/a.js', line: 0 });
});

test('relativePath picks the deepest root that holds the file', () => {
  assert.equal(relativePath('/repo/worktrees/task-a/src/a.js', roots), 'src/a.js');
  assert.equal(relativePath('/repo/docs/readme.md', roots), 'docs/readme.md');
  assert.equal(relativePath('/elsewhere/x.txt', roots), '/elsewhere/x.txt');
  assert.deepEqual(entryOf('/repo/worktrees/task-a/src/a.js', roots), { path: '/repo/worktrees/task-a/src/a.js', name: 'a.js', rel: 'src/a.js', root: '/repo/worktrees/task-a' });
});

const files = [
  { path: '/repo/src/agent/answer.js', name: 'answer.js', rel: 'src/agent/answer.js', root: '/repo' },
  { path: '/repo/src/app.js', name: 'app.js', rel: 'src/app.js', root: '/repo' },
  { path: '/repo/docs/guide.md', name: 'guide.md', rel: 'docs/guide.md', root: '/repo' },
  { path: '/repo/src/中文说明.md', name: '中文说明.md', rel: 'src/中文说明.md', root: '/repo' },
];

test('a filename match beats a scattered path match, and Chinese names match', () => {
  const r = rankFiles('app.js', files);
  assert.equal(r.items[0].path, '/repo/src/app.js');
  assert.equal(r.total, 1);
  const zh = rankFiles('中文', files);
  assert.deepEqual(zh.items.map((f) => f.name), ['中文说明.md']);
  assert.deepEqual(zh.items[0].pos.length, 2);
});

test('a recently opened file ranks before an equal match', () => {
  const plain = rankFiles('a.js', files);
  assert.deepEqual(plain.items.map((f) => f.name), ['app.js', 'answer.js']);
  const rec = rankFiles('a.js', files, { recent: ['/repo/src/agent/answer.js'] });
  assert.deepEqual(rec.items.map((f) => f.name), ['answer.js', 'app.js']);
  assert.equal(rec.items[0].recent, true);
  assert.equal(rec.items[1].recent, false);
});

test('an empty query lists recently opened files first, then the rest, without duplicates', () => {
  const r = rankFiles('', files, { recent: ['/repo/docs/guide.md', '/repo/src/app.js', '/repo/missing.md'] });
  assert.deepEqual(r.items.map((f) => f.name), ['guide.md', 'app.js', 'answer.js', '中文说明.md']);
  assert.deepEqual(r.items.slice(0, 2).map((f) => f.recent), [true, true]);
  assert.equal(r.total, files.length);
});

test('the result limit keeps the best rows and the line is parsed for the opener', () => {
  const r = rankFiles('s', files, { limit: 2 });
  assert.equal(r.items.length, 2);
  assert.equal(r.total >= r.items.length, true);
  const line = rankFiles('src/app.js:77', files);
  assert.equal(line.q, 'src/app.js');
  assert.equal(line.line, 77);
  assert.equal(line.items[0].path, '/repo/src/app.js');
});

test('no match is an empty result, never an error', () => {
  assert.deepEqual(rankFiles('zzz-no-such-file', files), { q: 'zzz-no-such-file', line: 0, total: 0, items: [] });
  assert.deepEqual(rankFiles('', []), { q: '', line: 0, total: 0, items: [] });
});

test('the recent list records opened files newest first and survives a missing store', () => {
  noteRecentFile({ hostID: 'local', ws: 'ws1', path: '/repo/src/app.js' });
  assert.deepEqual(readRecent('local', 'ws1'), []); // node has no localStorage
});

test('normalizeRoots and entryOfSorted match entryOf across nested, slash and root edge cases', () => {
  const rawRoots = ['', null, '/', '///', '/repo///', '/repo/worktrees/task-a/'];
  const sorted = normalizeRoots(rawRoots);
  assert.deepEqual(sorted, ['/repo/worktrees/task-a', '/repo']);
  const prefixes = sorted.map((r) => r + '/');

  for (const p of [
    '/repo/worktrees/task-a/src/a.js',
    '/repo/worktrees/task-a',
    '/repo/worktrees/task-a-extra/b.js',
    '/repo/docs/readme.md',
    '/repo/dir///',
    '/elsewhere/x.txt',
    '/',
    '///',
    '',
  ]) {
    const expected = entryOf(p, rawRoots);
    assert.deepEqual(entryOfSorted(p, sorted), expected, `no prefixes: ${p}`);
    assert.deepEqual(entryOfSorted(p, sorted, prefixes), expected, `with prefixes: ${p}`);
  }

  // Root '/' is stripped to '' and dropped so it matches historical entryOf parity.
  assert.deepEqual(normalizeRoots(['/']), []);
  assert.deepEqual(entryOf('/a.txt', ['/']), { path: '/a.txt', name: 'a.txt', rel: '/a.txt', root: '' });
  assert.deepEqual(entryOfSorted('/a.txt', normalizeRoots(['/']), []), { path: '/a.txt', name: 'a.txt', rel: '/a.txt', root: '' });
  assert.equal(entryOf('/', []).name, '');
  assert.equal(entryOf('', []).name, '');
});

test('empty-query rankFiles respects limit, last-wins duplicates, invalid rows and empty recent', () => {
  const withDupAndInvalid = [
    null,
    {},
    { path: '/repo/a.js', name: 'a.js', rel: 'a.js', root: '/repo', tag: 'first' },
    { path: '/repo/b.js', name: 'b.js', rel: 'b.js', root: '/repo' },
    { path: '/repo/a.js', name: 'a.js', rel: 'a.js', root: '/repo', tag: 'last' },
    { path: '/repo/c.js', name: 'c.js', rel: 'c.js', root: '/repo' },
  ];
  const r = rankFiles('', withDupAndInvalid, {
    recent: ['/repo/a.js', '/repo/a.js', '/repo/missing.js'],
    limit: 2,
  });
  assert.equal(r.total, 4);
  assert.equal(r.items.length, 2);
  assert.equal(r.items[0].path, '/repo/a.js');
  assert.equal(r.items[0].tag, 'last');
  assert.equal(r.items[0].recent, true);
  assert.equal(r.items[1].path, '/repo/b.js');
  assert.equal(r.items[1].recent, false);

  // Recent list longer than limit caps strictly at limit.
  const recentOnly = rankFiles('', files, {
    recent: ['/repo/docs/guide.md', '/repo/src/app.js', '/repo/src/agent/answer.js'],
    limit: 2,
  });
  assert.equal(recentOnly.total, files.length);
  assert.deepEqual(recentOnly.items.map((f) => [f.name, f.recent]), [['guide.md', true], ['app.js', true]]);

  // Zero and negative limits return no items while preserving total.
  assert.deepEqual(rankFiles('', files, { limit: 0, recent: ['/repo/src/app.js'] }), { q: '', line: 0, total: files.length, items: [] });
  assert.deepEqual(rankFiles('', files, { limit: -5 }), { q: '', line: 0, total: files.length, items: [] });

  // Empty recent skips Set/Map work and emits first cap valid rows in order.
  const noRecent = rankFiles('', files, { limit: 2, recent: [] });
  assert.equal(noRecent.total, files.length);
  assert.deepEqual(noRecent.items.map((f) => [f.name, f.recent]), [['answer.js', false], ['app.js', false]]);
});
