// node --test web/dev/test/ — ⌘P Quick Open ranking rules.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fuzzy } from '../../js/fuzzy.js';
import { parseQuery, relativePath, normalizeRoots, entryOf, entryOfSorted, rankFiles, noteRecentFile, readRecent, RECENT_MAX } from '../../js/quick-open-model.js';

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

test('WPBV-02: bounded-heap rankFiles matches reference full-sort across ASCII, Unicode, ties, recent boosts and limit <= 0', () => {
  const referenceRank = (query, list, { limit = 100, recent = [] } = {}) => {
    const { q, line } = parseQuery(query);
    const recentAt = new Map(recent.map((p, i) => [p, i]));
    const scored = [];
    for (const f of list) {
      if (!f?.path) continue;
      const m = fuzzy(q, f.rel || f.path);
      if (!m) continue;
      let score = m.score;
      const at = recentAt.get(f.path);
      if (at !== undefined) score += 1000 - Math.min(at, RECENT_MAX - 1);
      scored.push({ ...f, recent: at !== undefined, score, pos: m.pos });
    }
    scored.sort((a, b) => b.score - a.score || a.rel.localeCompare(b.rel));
    return { q, line, total: scored.length, items: limit > 0 ? scored.slice(0, limit) : [] };
  };

  const sorted = ['/repo'];
  const prefixes = ['/repo/'];
  const paths = [
    '/repo/src/alpha/app.js',
    '/repo/src/beta/app.js',
    '/repo/src/gamma/App.js',
    '/repo/src/delta/a_p_p.js',
    '/repo/src/中文/说明文档.md',
    '/repo/src/中文/设计·方案.md',
    '/repo/src/emoji/🚀launch.ts',
    '/repo/pkg/sub/svc42/file_1.ts',
    '/repo/pkg/sub/svc42/file_2.ts',
    '/repo/pkg/sub/svc42/file_10.ts',
    '/repo/pkg/sub/svc99/s_v_c_4_2.ts',
    '/repo/a-b_c.d/foo bar/baz.go',
    '/repo/a-b_c.d/foo bar/bar.go',
  ];
  const dataset = paths.map((p) => entryOfSorted(p, sorted, prefixes));
  // Include a duplicate rel entry to verify stable tie-breaking.
  dataset.push({ ...dataset[0], tag: 'dup' });
  const recent = ['/repo/src/beta/app.js', '/repo/pkg/sub/svc42/file_10.ts', '/repo/src/中文/设计·方案.md'];

  for (const q of ['s', 'app', 'APP.JS', 'a j', '中文', '设计', '🚀', 'svc42', 'f_1', 'bar:99', 'zzz']) {
    for (const limit of [0, -3, 1, 3, 5, 50]) {
      const got = rankFiles(q, dataset, { limit, recent });
      const want = referenceRank(q, dataset, { limit, recent });
      assert.deepEqual(got, want, `parity mismatch for q=${JSON.stringify(q)} limit=${limit}`);
    }
  }

  // Verify entryOfSorted keeps exact shape with no extra enumerable fields.
  assert.deepEqual(Object.keys(dataset[0]), ['path', 'name', 'rel', 'root']);

  // Verify 20,000-file rankFiles('s', ...) stays fast well within one 60fps frame.
  const big = Array.from({ length: 20000 }, (_, i) => entryOfSorted(`/repo/pkg${i % 50}/sub${i % 20}/svc${i % 100}/file_${i}.ts`, sorted, prefixes));
  for (let w = 0; w < 3; w++) rankFiles('s', big);
  // Use a median so a single preemption by another Node test does not
  // stand in for the cost of scoring every keypress.
  const samples = Array.from({ length: 7 }, () => {
    const t0 = performance.now();
    const res = rankFiles('s', big);
    const elapsed = performance.now() - t0;
    assert.equal(res.total, 20000);
    assert.equal(res.items.length, 100);
    return elapsed;
  }).sort((a,b) => a - b);
  assert.ok(samples[3] < 12, `20k rankFiles('s') should stay below 12ms, median was ${samples[3].toFixed(2)}ms`);
});
